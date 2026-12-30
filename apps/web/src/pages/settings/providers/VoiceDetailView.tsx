import { useQueryClient } from '@tanstack/react-query'
import {
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@memohai/ui'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  speechCapabilityQueries,
  transcriptionCapabilityQueries,
  useCurrentTeamId,
  useDeleteModelMutation,
  useProviderTemplateQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { toastApiError } from '@/shared/feedback/toast-error'
import { CapabilityProvider } from './CapabilityProvider'
import { mediaEditor, mediaModels } from './MediaModelList'
import { useNativeProvider } from './native-providers'
import { CreateModelDialog } from './CreateModelDialog'
import {
  type ProviderRecord,
  type SpeechModelRecord,
  type SpeechProviderMetaRecord,
  type SpeechProviderRecord,
  type TranscriptionModelRecord,
} from './gallery-sections'
import { useMediaProviderForm } from './useMediaProviderForm'
import {
  VoiceModelConfigEditor,
  type AudioConfigSchemaSpec,
} from './VoiceModelConfigEditor'

export type AudioDomain = 'speech' | 'transcription'

export type TemplateAudioProvider = SpeechProviderRecord & {
  readonly provider_template_id?: string
}

type AudioModelRecord = SpeechModelRecord | TranscriptionModelRecord

export interface VoiceDetailViewProps {
  readonly domain: AudioDomain
  readonly provider: TemplateAudioProvider
  readonly onProviderChange: (provider: TemplateAudioProvider) => void
  readonly onMaterialized: (provider: ProviderRecord) => void
  readonly onDeleted: () => void
  readonly onDirtyChange?: (dirty: boolean) => void
}

export function VoiceDetailView({
  domain,
  provider,
  onProviderChange,
  onMaterialized,
  onDeleted,
  onDirtyChange,
}: VoiceDetailViewProps) {
  const m = useMessages()
  const native = useNativeProvider()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()

  const isSpeech = domain === 'speech'
  const capability = isSpeech ? speechCapabilityQueries : transcriptionCapabilityQueries

  const providerId = provider.id ?? ''
  const templateId = providerId ? '' : (provider.provider_template_id ?? '')

  const detailQuery = capability.useDetailQuery(providerId, { enabled: Boolean(providerId) })
  const metaQuery = capability.useMetaQuery()
  const providerModelsQuery = capability.useProviderModelsQuery(providerId, {
    enabled: Boolean(providerId),
  })
  const templateQuery = useProviderTemplateQuery(templateId, { enabled: Boolean(templateId) })

  const deleteModelMutation = useDeleteModelMutation()
  const importSpeechModelsMutation = speechCapabilityQueries.useImportModelsMutation()
  const importTranscriptionModelsMutation = transcriptionCapabilityQueries.useImportModelsMutation()
  const updateSpeechModelMutation = speechCapabilityQueries.useUpdateModelMutation()
  const updateTranscriptionModelMutation = transcriptionCapabilityQueries.useUpdateModelMutation()
  const testSpeechModelMutation = speechCapabilityQueries.useTestModelMutation()
  const testTranscriptionModelMutation = transcriptionCapabilityQueries.useTestModelMutation()

  const serverDetail = detailQuery.data as SpeechProviderRecord | undefined
  const [importLoading, setImportLoading] = useState(false)
  const [createModelOpen, setCreateModelOpen] = useState(false)
  const [editingModel, setEditingModel] = useState<AudioModelRecord | null>(null)
  const displayEditingModel = useRetainedValue(editingModel)

  const metaList = (metaQuery.data ?? []) as SpeechProviderMetaRecord[]
  const currentMeta =
    metaList.find((item) => item.provider === provider.client_type) ?? null


  const templateModels: AudioModelRecord[] = (templateQuery.data?.models ?? [])
    .filter((item) => Boolean(item.model_id?.trim()))
    .map((item) => ({
      model_id: item.model_id,
      name: item.name,
      provider_type: provider.client_type,
      config: { ...(item.config ?? {}) },
    }))

  const providerModels: AudioModelRecord[] = providerId
    ? ((providerModelsQuery.data as AudioModelRecord[] | undefined) ?? [])
    : templateModels

  function getModelSchema(modelId: string): AudioConfigSchemaSpec | null {
    if (!currentMeta) return null
    const models = isSpeech
      ? (currentMeta.synthesis_models ?? currentMeta.models ?? [])
      : (currentMeta.transcription_models ?? currentMeta.models ?? [])
    const exact = models.find((item) => item.id === modelId)
    const defaultId = isSpeech
      ? (currentMeta.default_synthesis_model ?? currentMeta.default_model)
      : (currentMeta.default_transcription_model ?? currentMeta.default_model)
    const fallback =
      exact ?? (defaultId ? models.find((item) => item.id === defaultId) : undefined) ?? models[0]
    return (fallback?.config_schema ?? fallback?.capabilities?.config_schema ?? null) as AudioConfigSchemaSpec | null
  }

  async function invalidateAudioQueries(targetId?: string) {
    const idToUse = targetId ?? providerId
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: capability.keys.list(teamId) }),
      queryClient.invalidateQueries({ queryKey: capability.keys.models(teamId) }),
      ...(idToUse
        ? [
            queryClient.invalidateQueries({ queryKey: capability.keys.detail(teamId, idToUse) }),
            queryClient.invalidateQueries({
              queryKey: capability.keys.providerModels(teamId, idToUse),
            }),
          ]
        : []),
    ])
  }

  async function importDomainModels(targetId: string) {
    const raw = isSpeech
      ? await importSpeechModelsMutation.mutateAsync({ id: targetId, body: undefined })
      : await importTranscriptionModelsMutation.mutateAsync({ id: targetId, body: undefined })
    return raw as { readonly created?: number; readonly skipped?: number } | undefined
  }

  const editor = useMediaProviderForm({
    domain, provider, serverDetail, onMaterialized, onDirtyChange, onDeleted,
    schema: currentMeta?.config_schema, queries: [metaQuery, detailQuery],
    onProviderChange: next => onProviderChange(next as TemplateAudioProvider),
    importModels: importDomainModels,
    invalidate: invalidateAudioQueries,
  })

  async function handleImportModels() {
    if (!providerId || importLoading) return
    setImportLoading(true)
    try {
      await importDomainModels(providerId)
      toast.success(isSpeech ? m.speech_importSuccess() : m.transcription_importSuccess())
      await Promise.all([
        invalidateAudioQueries(providerId),
        queryClient.invalidateQueries({ queryKey: capability.keys.meta(teamId) }),
      ])
    } catch (error) {
      toastApiError(error, isSpeech ? m.speech_importFailed() : m.transcription_importFailed())
    } finally {
      setImportLoading(false)
    }
  }

  async function handleSaveModel(modelId: string, config: Record<string, unknown>) {
    const model = providerModels.find((item) => item.id === modelId)
    if (!model || deleteModelMutation.isPending) return
    try {
      if (isSpeech) {
        await updateSpeechModelMutation.mutateAsync({
          id: modelId,
          body: {
            name: model.name ?? model.model_id ?? modelId,
            config,
          },
        })
      } else {
        await updateTranscriptionModelMutation.mutateAsync({
          id: modelId,
          body: {
            name: model.name ?? model.model_id ?? modelId,
            config,
          },
        })
      }
      toast.success(isSpeech ? m.speech_saveSuccess() : m.transcription_saveSuccess())
      await invalidateAudioQueries(providerId)
      setEditingModel(current => current?.id === modelId ? null : current)
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleTestModel(
    modelId: string,
    payload: string | File,
    config: Record<string, unknown>,
  ): Promise<Blob | { readonly text?: string; readonly language?: string }> {
    if (isSpeech) {
      return testSpeechModelMutation.mutateAsync({
        id: modelId,
        body: { text: payload as string, config },
      })
    }
    const result = await testTranscriptionModelMutation.mutateAsync({
      id: modelId,
      body: {
        file: payload as File,
        config: JSON.stringify(config),
      },
    })
    return (result ?? {}) as { readonly text?: string; readonly language?: string }
  }

  async function handleDeleteModel(modelId: string) {
    if (!modelId || deleteModelMutation.isPending) return
    try {
      await deleteModelMutation.mutateAsync({ id: modelId, providerId })
      setEditingModel(current => current?.id === modelId ? null : current)
      toast.success(m.common_deleteSuccess())
      await invalidateAudioQueries(providerId)
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  const createModel = providerId && (
    <CreateModelDialog
      open={createModelOpen}
      onOpenChange={setCreateModelOpen}
      providerId={providerId}
      defaultType={domain}
      hideType
      typeOptions={[
        {
          value: domain,
          label: isSpeech ? m.sidebar_speech() : m.sidebar_transcription(),
        },
      ]}
      onCreated={() => {
        void invalidateAudioQueries(providerId)
      }}
    />
  )
  const modelEditor = displayEditingModel?.id && (
    <VoiceModelConfigEditor
      key={displayEditingModel.id}
      native={native && editingModel?.id ? mediaEditor(
        editingModel.id, editingModel.name || editingModel.model_id || '', () => setEditingModel(null),
        handleDeleteModel, deleteModelMutation.isPending,
      ) : undefined}
      config={(displayEditingModel.config as Record<string, unknown> | undefined) ?? {}}
      schema={getModelSchema(displayEditingModel.model_id ?? '')}
      mode={isSpeech ? 'synthesis' : 'transcription'}
      onTest={(payload, cfg) => handleTestModel(displayEditingModel.id!, payload, cfg)}
      onSave={(cfg) => handleSaveModel(displayEditingModel.id!, cfg)}
    />
  )

  if (native) {
    if (createModelOpen && providerId) return createModel
    if (editingModel?.id) return modelEditor
  }

  const list = providerId ? providerModelsQuery : templateQuery
  const models = mediaModels({
    title: isSpeech ? m.speech_synthesis_models() : m.transcription_models(),
    empty: isSpeech ? m.speech_noModels() : m.transcription_noModels(),
    importLabel: isSpeech ? m.speech_importModels() : m.transcription_importModels(),
    models: providerModels, configured: Boolean(providerId), importing: importLoading,
    loading: list.isLoading, retry: list.isError ? () => void list.refetch() : undefined,
    onAdd: () => setCreateModelOpen(true), onImport: handleImportModels, onEdit: setEditingModel,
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
        <DialogContent size="2xl" showClose>
          <DialogHeader>
            <DialogTitle>
              {displayEditingModel?.name || displayEditingModel?.model_id || ''}
            </DialogTitle>
          </DialogHeader>
          <DialogBody>
            {modelEditor}
          </DialogBody>
        </DialogContent>
      </Dialog>
    </CapabilityProvider>
  )
}
