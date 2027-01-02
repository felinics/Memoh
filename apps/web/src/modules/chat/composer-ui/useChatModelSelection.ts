import { useState } from 'react'
import { useChatCatalog } from '@/data/chat/chatCatalog'
import type { ChatSession } from '@/data/chat/chatHistory'
import type { ChatTarget, useChatTurn } from '@/data/chat/chatTurn'
import {
  displayedEffort,
  normalizeReasoningOptions,
  selectableEfforts,
  type NormalizedReasoningOptions,
} from '@/shared/model-select/reasoning-effort'
import { readComposerPairDraft, writeComposerPairDraft } from '../composer/composer-pair-storage'

export interface ChatModelOption {
  readonly id: string
  readonly modelSlug: string
  readonly displayName: string
  readonly description?: string
  readonly providerId: string
  readonly providerName: string
  readonly reasoning: NormalizedReasoningOptions | null
}

export function getModelEffortChoices(model: ChatModelOption): string[] {
  return selectableEfforts(model.reasoning)
}

function targetFor(model: ChatModelOption, effort: string): ChatTarget {
  return {
    providerId: model.providerId,
    model: model.modelSlug,
    reasoningEffort: effort === 'disable' ? 'none' : effort || undefined,
  }
}

export type ChatModelSelection = ReturnType<typeof useChatModelSelection>

// The draft preference is local. Once a turn starts, only the conversation
// snapshot (or its first pending input) can supply the active model.
export function useChatModelSelection(session: ChatSession, turn: ReturnType<typeof useChatTurn>) {
  const catalog = useChatCatalog(session)
  const choiceScope = JSON.stringify([session.tenantId, session.userId, 'default'])
  const [choice, setChoice] = useState(() => readComposerPairDraft(choiceScope))
  const models: ChatModelOption[] = (catalog.data ?? []).map(({ slug, name, effort, providerId, providerName }) => ({
    id: JSON.stringify([providerId, slug]), modelSlug: slug, displayName: name, providerId, providerName,
    reasoning: normalizeReasoningOptions({
      supported: !!effort?.supportedLevels.length,
      efforts: effort?.supportedLevels,
      defaultEffort: effort?.defaultLevel,
      canDisable: effort?.supportedLevels.includes('none'),
    }),
  }))
  const saved = turn.history.data
  const selected = saved ?? turn.live?.target
  const activeModel = selected
    ? models.find(model => model.providerId === selected.providerId && model.modelSlug === selected.model) ?? null
    : session.resume ? null : models.find(model => model.id === choice?.model_id) ?? models[0] ?? null
  const activeEffort = displayedEffort(selected ? selected.reasoningEffort ?? '' : choice?.reasoning_effort ?? '', activeModel?.reasoning)
  const disabled = saved ? !turn.canConfigure : turn.busy || !!turn.stop

  function selectModel(id: string, effort = '') {
    const model = models.find(entry => entry.id === id)
    if (!model || disabled) return
    const level = displayedEffort(effort, model.reasoning)
    if (saved) {
      void turn.submitControl({ case: 'config', value: { ...targetFor(model, level), resume: false } })
    } else {
      const next = { model_id: id, reasoning_effort: level }
      writeComposerPairDraft(choiceScope, next)
      setChoice(next)
    }
  }
  return {
    models, activeModel, activeEffort, disabled, selectModel,
    isLoading: catalog.isPending,
    isError: catalog.isError,
    sendTarget: activeModel ? selected ?? targetFor(activeModel, activeEffort) : null,
  }
}
