import { Badge, Button, ConfirmPopover, DetailSubView, SettingsRow, SettingsSection, useIsMobileViewport } from '@memohai/ui'
import { useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  useBotMemoryUsageQuery,
  useBotSettingsQuery,
  useClearBotMemoryMutation,
  useMemoryConfigQuery,
  useRebuildBotMemoryMutation,
  useUpdateMemoryConfigMutation,
  useUpsertBotSettingsMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { formatMetricBytes } from '@/shared/format'
import { BotModelSelect } from '../model/BotModelSelect'
import type { MemoryStatusLike } from './memory-helpers'

interface RebuildResultLike {
  readonly fs_count?: number
  readonly restored_count?: number
  readonly storage_count?: number
}

export interface MemoryAdvancedViewProps {
  readonly onBack: () => void
  readonly botId: string
  readonly teamId?: string
  readonly memoryStatus: MemoryStatusLike | null
  readonly statusLoading?: boolean
  readonly onSynced: () => void
  readonly onCleared: () => void
}

export function MemoryAdvancedView({
  onBack,
  botId,
  teamId,
  memoryStatus,
  statusLoading = false,
  onSynced,
  onCleared,
}: MemoryAdvancedViewProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const settingsQuery = useBotSettingsQuery(botId, undefined, {
    teamId,
    enabled: Boolean(botId),
  })
  const memoryConfigQuery = useMemoryConfigQuery({
    teamId,
  })
  const memoryUsageQuery = useBotMemoryUsageQuery(botId, {
    teamId,
    enabled: Boolean(botId),
  })

  const upsertBotSettings = useUpsertBotSettingsMutation()
  const updateMemoryConfig = useUpdateMemoryConfigMutation()
  const rebuildMemory = useRebuildBotMemoryMutation()
  const clearMemory = useClearBotMemoryMutation()

  const [pendingMemoryModelId, setPendingMemoryModelId] = useState<string | null>(null)
  const [embeddingDraft, setEmbeddingDraft] = useState<string | null>(null)
  const memoryModelQueueRef = useRef<Promise<void>>(Promise.resolve())
  const latestMemoryPickRef = useRef<string | null>(null)

  const serverMemoryModelId = settingsQuery.data?.memory_llm_model_id ?? ''
  const memoryModelValue = pendingMemoryModelId ?? serverMemoryModelId

  const serverEmbeddingModelId = memoryConfigQuery.data?.embedding_model_id ?? ''
  const embeddingModelValue = embeddingDraft ?? serverEmbeddingModelId
  const embeddingDirty =
    memoryConfigQuery.data !== undefined && embeddingModelValue !== serverEmbeddingModelId

  const syncDescription = statusLoading
    ? m.common_loading()
    : !memoryStatus
      ? m.bots_memory_advanced_healthUnavailable()
      : memoryStatus.degraded
        ? m.bots_memory_degradedDesc()
        : m.bots_memory_advanced_healthOk()

  function handleMemoryModelChange(nextValue: string) {
    if (settingsQuery.data === undefined) return
    setPendingMemoryModelId(nextValue)
    latestMemoryPickRef.current = nextValue

    memoryModelQueueRef.current = memoryModelQueueRef.current.then(async () => {
      try {
        await upsertBotSettings.mutateAsync({
          botId,
          teamId,
          body: { memory_llm_model_id: nextValue },
        })
        if (latestMemoryPickRef.current === nextValue) {
          setPendingMemoryModelId(null)
        }
        toast.success(m.memory_saveSuccess())
      } catch (error) {
        if (latestMemoryPickRef.current === nextValue) {
          setPendingMemoryModelId(null)
        }
        toastApiError(error, m.common_saveFailed())
      }
    })
  }

  async function handleSaveEmbeddingModel() {
    if (!embeddingDirty || updateMemoryConfig.isPending) return
    try {
      await updateMemoryConfig.mutateAsync({
        teamId,
        body: { embedding_model_id: embeddingModelValue },
      })
      setEmbeddingDraft(null)
      toast.success(m.memory_saveSuccess())
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function handleRebuild() {
    const trimmedBotId = botId.trim()
    if (!trimmedBotId) return
    try {
      const data = (await rebuildMemory.mutateAsync({
        botId: trimmedBotId,
        teamId,
      })) as RebuildResultLike | undefined
      toast.success(
        m.bots_memory_advanced_syncSuccess({
          fsCount: data?.fs_count ?? 0,
          restoredCount: data?.restored_count ?? 0,
          storageCount: data?.storage_count ?? 0,
        }),
      )
      onSynced()
    } catch (error) {
      toastApiError(error, m.bots_memory_advanced_syncFailed())
    }
  }

  const usageCount = memoryUsageQuery.data?.count
  const usageBytes =
    memoryUsageQuery.data?.estimated_storage_bytes ?? memoryUsageQuery.data?.total_text_bytes

  async function handleClearMemory() {
    const trimmedBotId = botId.trim()
    if (!trimmedBotId || clearMemory.isPending) return
    try {
      await clearMemory.mutateAsync({
        botId: trimmedBotId,
        teamId,
      })
      void memoryUsageQuery.refetch()
      toast.success(m.common_deleteSuccess())
      onCleared()
    } catch (error) {
      toastApiError(error, m.bots_memory_deleteFailed())
    }
  }

  return (
    <DetailSubView
      backLabel={m.common_back()}
      title={isMobile ? m.bots_memory_advanced_pageTitle() : undefined}
      onBack={onBack}
      dirty={embeddingDirty}
    >
      <div className="space-y-5 md:space-y-7">
        <SettingsSection>
          <SettingsRow
            stack="sm"
            label={m.bots_memory_advanced_memoryModel()}
            description={m.bots_memory_advanced_memoryModelDescription()}
          >
            <BotModelSelect
              className="@[420px]/settings-card:max-w-60"
              aria-label={m.bots_memory_advanced_memoryModel()}
              modelType="chat"
              teamId={teamId}
              value={memoryModelValue}
              onValueChange={handleMemoryModelChange}
              disabled={settingsQuery.isLoading}
              noneLabel={m.bots_memory_advanced_memoryModelPlaceholder()}
            />
          </SettingsRow>
          <SettingsRow
            stack="sm"
            label={
              <span className="flex flex-wrap items-center gap-1.5">
                {m.memory_semanticEmbeddingModel()}
                {embeddingDirty && <Badge variant="warning" size="xs">{m.common_unsaved()}</Badge>}
              </span>
            }
            description={m.bots_memory_advanced_embeddingModelDescription()}
          >
            <div className="flex min-w-0 items-center gap-3">
              <BotModelSelect
                className="@[420px]/settings-card:max-w-60"
                aria-label={m.memory_semanticEmbeddingModel()}
                modelType="embedding"
                teamId={teamId}
                value={embeddingModelValue}
                onValueChange={setEmbeddingDraft}
                disabled={memoryConfigQuery.isLoading}
              />
              {embeddingDirty && (
                <Button
                  variant="primary"
                  size="sm"
                  loading={updateMemoryConfig.isPending}
                  onClick={() => {
                    void handleSaveEmbeddingModel()
                  }}
                >
                  {m.common_save()}
                </Button>
              )}
            </div>
          </SettingsRow>
        </SettingsSection>

        <SettingsSection>
          <SettingsRow label={m.memory_builtinTitle()} description={syncDescription}>
            <ConfirmPopover
              title={m.bots_memory_advanced_syncAction()}
              description={syncDescription}
              confirmLabel={m.bots_memory_advanced_syncAction()}
              cancelLabel={m.common_cancel()}
              disabled={!memoryStatus?.can_manual_sync || rebuildMemory.isPending}
              loading={rebuildMemory.isPending}
              onConfirm={handleRebuild}
              trigger={
                <Button
                  variant="secondary"
                  size="sm"
                  className="shrink-0"
                  disabled={!memoryStatus?.can_manual_sync}
                  loading={rebuildMemory.isPending}
                >
                  {m.bots_memory_advanced_syncAction()}
                </Button>
              }
            />
          </SettingsRow>
          <SettingsRow
            label={m.bots_memory_totalCount()}
            description={
              memoryUsageQuery.isLoading
                ? m.common_loading()
                : usageCount !== undefined
                  ? `${usageCount}, ${m.bots_container_metricsLabels_storage()} ${formatMetricBytes(usageBytes ?? 0)}`
                  : m.common_noData()
            }
          >
            <ConfirmPopover
              destructive
              title={m.common_clear()}
              description={
                typeof usageCount === 'number' && usageCount > 0
                  ? m.common_batchDeleteConfirm({ count: usageCount })
                  : m.bots_memory_deleteConfirm()
              }
              confirmLabel={m.common_clear()}
              cancelLabel={m.common_cancel()}
              disabled={clearMemory.isPending || usageCount === 0}
              loading={clearMemory.isPending}
              onConfirm={handleClearMemory}
              trigger={
                <Button
                  variant="secondary"
                  size="sm"
                  className="shrink-0 text-danger hover:bg-danger/10 hover:text-danger"
                  disabled={usageCount === 0}
                  loading={clearMemory.isPending}
                >
                  {m.common_clear()}
                </Button>
              }
            />
          </SettingsRow>
        </SettingsSection>
      </div>
    </DetailSubView>
  )
}
