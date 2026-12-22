import type { useModelsQuery, useProvidersQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { reconcileStoredEffort } from '@/shared/model-select'
import { BotPreferenceRow } from '../BotPreferenceRow'
import type { BotPreferences } from '../use-bot-preferences'
import { BotModelSelect } from './BotModelSelect'

interface DefaultModelRowProps {
  readonly preferences: BotPreferences
  readonly modelsQuery: ReturnType<typeof useModelsQuery>
  readonly providersQuery: ReturnType<typeof useProvidersQuery>
  readonly target?: string
  readonly compact?: boolean
}

export function DefaultModelRow({ preferences, modelsQuery, providersQuery, target, compact }: DefaultModelRowProps) {
  const m = useMessages()
  const { query, settings, disabled, save } = preferences
  const models = (modelsQuery.data ?? []).filter(item => item.type === 'chat' && item.enable !== false)
  const label = m.bots_settings_defaultModel()
  const chatModelId = settings?.chat_model_id?.trim() ?? ''
  const reasoningEffort = settings?.reasoning_effort ?? ''

  function handleChatModelChange(nextModelId: string) {
    const nextModel = models.find((item) => item.id === nextModelId)
    const patch: Parameters<typeof save>[0] = { chat_model_id: nextModelId }
    if (nextModel?.reasoning?.supported) {
      const reconciled = reconcileStoredEffort(reasoningEffort, nextModel.reasoning)
      if (reconciled !== reasoningEffort) {
        patch.reasoning_effort = reconciled
      }
    }
    save(patch)
  }

  return (
    <BotPreferenceRow target={target} compact={compact} label={label} sources={[query, modelsQuery, providersQuery]}>
      <BotModelSelect
        aria-label={label}
        value={chatModelId}
        models={models}
        providers={providersQuery.data ?? []}
        disabled={disabled}
        showReasoning
        reasoningEffort={reasoningEffort}
        onReasoningEffortChange={(effort) => save({ reasoning_effort: effort })}
        onModelAndEffortChange={(nextModelId, effort) =>
          save({ chat_model_id: nextModelId, reasoning_effort: effort })
        }
        onValueChange={handleChatModelChange}
      />
    </BotPreferenceRow>
  )
}
