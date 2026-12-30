import { workspaceExtensions } from '@/data/edition-extensions'
import { useEffect, useRef } from 'react'
import {
  useBotAgentModelsQuery,
  useModelPreferenceSeedQuery,
  useModelsQuery,
  useProvidersQuery,
  useServerCapabilitiesQuery,
  type SessionRecord,
  useUpdateSessionModelPreferenceMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import {
  REASONING_EFFORT_DISABLE,
  displayedEffort,
  formatReasoningEffortLabel,
  getModelDescription,
  normalizeReasoningEffortToken,
  normalizeReasoningOptions,
  reconcileStoredEffort,
  selectableEfforts,
  type NormalizedReasoningOptions,
} from '@/shared/model-select/reasoning-effort'
import {
  readComposerPairDraft,
  useComposerPair,
  writeComposerPairDraft,
  type ComposerPairValue,
  type ComposerPairWireOptions,
} from '../composer/useComposerPair'
import type {
  ExternalAgentEffortOption,
  ExternalAgentModelBridge,
} from './ExternalAgentControlBar'

export { formatReasoningEffortLabel }

export type ChatModelReasoningOption = NormalizedReasoningOptions

export interface ChatModelOption {
  readonly id: string
  readonly modelSlug: string
  readonly displayName: string
  readonly description?: string
  readonly providerId: string
  readonly providerName: string
  readonly providerManaged?: boolean
  readonly acceptsPdf?: boolean
  readonly unavailablePermissionModes?: readonly string[]
  readonly reasoning: ChatModelReasoningOption | null
}

function buildReasoningFromExternalEfforts(
  efforts: readonly ExternalAgentEffortOption[] | undefined,
  defaultEffort?: string,
): ChatModelReasoningOption | null {
  if (!efforts || efforts.length === 0) return null
  const tokens = efforts
    .map((item) => normalizeReasoningEffortToken(item.id))
    .filter(Boolean)
  if (tokens.length === 0) return null
  const canDisable = tokens.includes(REASONING_EFFORT_DISABLE)
  const nonDisableTokens = tokens.filter((token) => token !== REASONING_EFFORT_DISABLE)
  const def = normalizeReasoningEffortToken(defaultEffort) || nonDisableTokens[0] || tokens[0]
  return normalizeReasoningOptions({
    supported: true,
    canDisable,
    defaultEffort: def,
    defaultOff: def === REASONING_EFFORT_DISABLE,
    efforts: nonDisableTokens,
  })
}

export function getModelEffortChoices(model: ChatModelOption | null | undefined): string[] {
  return selectableEfforts(model?.reasoning)
}

export function resolveDefaultEffortForModel(
  model: ChatModelOption | null | undefined,
  preferredEffort = '',
): string {
  return reconcileStoredEffort(preferredEffort, model?.reasoning)
}

function alignNativeWireOptions(
  wire: ComposerPairWireOptions,
  activeModelId: string,
  botModelId: string,
): ComposerPairWireOptions {
  if (!activeModelId) return wire
  if (wire.model_id) {
    return wire.model_id === activeModelId ? wire : { ...wire, model_id: activeModelId }
  }
  if (activeModelId !== botModelId) {
    return { ...wire, model_id: activeModelId }
  }
  return wire
}

export interface UseChatModelSelectionOptions {
  readonly botId: string
  readonly sessionId: string | null
  readonly teamId?: string
  readonly session?: SessionRecord
  readonly botModelId: string
  readonly botSettingsReady: boolean
  readonly externalAgent?: ExternalAgentModelBridge
}

export interface ChatModelSelection {
  readonly models: readonly ChatModelOption[]
  readonly activeModel: ChatModelOption | null
  readonly activeModelManaged: boolean | undefined
  readonly activeEffort: string
  readonly pair: ComposerPairValue
  readonly wireOptions: ComposerPairWireOptions
  readonly isLoading: boolean
  readonly isExternalAgent: boolean
  readonly selectModel: (modelId: string) => void
  readonly selectModelAndEffort: (modelId: string, reasoningEffort: string) => void
  readonly captureSend: () => {
    wire: ComposerPairWireOptions
    finish: (confirmed: boolean) => void
  }
}

export function useChatModelSelection({
  botId,
  sessionId,
  teamId,
  session: sessionRecord,
  botModelId,
  botSettingsReady,
  externalAgent,
}: UseChatModelSelectionOptions): ChatModelSelection {
  const m = useMessages()
  const normalizedBotId = botId.trim()
  const normalizedSessionId = sessionId?.trim() || null
  const isExternal = externalAgent?.enabled === true
  const isAcp = isExternal && externalAgent.isAcp === true
  const isDirectExternal = isExternal && !isAcp

  const modelsQuery = useModelsQuery({ enabled: !isExternal, teamId })
  const providersQuery = useProvidersQuery({ enabled: !isExternal, teamId })
  const capabilitiesQuery = useServerCapabilitiesQuery({ enabled: !isExternal, teamId })
  const agentModelsQuery = useBotAgentModelsQuery(
    normalizedBotId,
    externalAgent?.botAgentId ?? '',
    {
      enabled: isDirectExternal && Boolean(normalizedBotId && externalAgent?.botAgentId),
      teamId,
    },
  )
  const seedQuery = useModelPreferenceSeedQuery(normalizedBotId, {
    enabled: !isExternal && Boolean(normalizedBotId),
    teamId,
  })
  const updatePreferenceMutation = useUpdateSessionModelPreferenceMutation()

  const providerMap = new Map<string, string>()
  const providerManagedMap = new Map<string, boolean | undefined>()
  for (const provider of providersQuery.data ?? []) {
    const providerId = provider.id?.trim() ?? ''
    if (!providerId) continue
    providerMap.set(providerId, provider.name?.trim() || providerId)
    providerManagedMap.set(providerId, workspaceExtensions().providerManaged?.(provider))
  }

  const models: ChatModelOption[] = []
  if (isAcp && externalAgent) {
    const sharedReasoning = buildReasoningFromExternalEfforts(
      externalAgent.acpEfforts,
      externalAgent.acpCurrentEffort,
    )
    for (const item of externalAgent.acpModels) {
      const id = item.id.trim()
      if (!id) continue
      models.push({
        id,
        modelSlug: id,
        displayName: item.name || id,
        description: item.description,
        providerId: 'acp',
        providerName: '',
        providerManaged: false,
        // A different model may have an entirely different effort list.
        reasoning: id === externalAgent.acpCurrentModelId ? sharedReasoning : null,
      })
    }
  } else if (isDirectExternal) {
    for (const item of agentModelsQuery.data?.models ?? []) {
      const id = item.id?.trim() ?? ''
      if (!id) continue
      const effortOptions: ExternalAgentEffortOption[] = (item.reasoning_efforts ?? [])
        .filter((e) => Boolean(e.id?.trim()))
        .map((e) => ({
          id: e.id!.trim(),
          name: e.name?.trim() || e.id!.trim(),
          description: e.description?.trim() || undefined,
        }))
      models.push({
        id,
        modelSlug: item.resolved_model_id?.trim() || id,
        unavailablePermissionModes: Array.isArray(item.unavailable_permission_modes) ? item.unavailable_permission_modes : undefined,
        displayName: item.name?.trim() || id,
        description: item.description?.trim() || undefined,
        providerId: externalAgent?.botAgentId || 'external',
        providerName: '',
        providerManaged: false,
        reasoning: buildReasoningFromExternalEfforts(
          effortOptions,
          item.default_reasoning_effort,
        ),
      })
    }
  } else {
    for (const item of modelsQuery.data ?? []) {
      if (item.type !== 'chat' || item.enable === false) continue
      const id = item.id?.trim() ?? ''
      if (!id) continue
      const modelSlug = item.model_id?.trim() ?? ''
      const displayName = item.name?.trim() || modelSlug || id
      const description = getModelDescription(item.config)
      const providerId = item.provider_id?.trim() ?? ''
      const providerName = providerId ? (providerMap.get(providerId) ?? providerId) : ''
      const providerManaged = providerId ? providerManagedMap.get(providerId) : undefined
      const reasoning = normalizeReasoningOptions(item.reasoning)
      models.push({
        id,
        modelSlug,
        displayName,
        description,
        providerId,
        providerName,
        providerManaged,
        acceptsPdf: item.config?.modalities?.input?.includes('pdf') ?? false,
        reasoning,
      })
    }
  }

  const seedRecord = seedQuery.data
  const botHasNoDefaultModel = botSettingsReady && !botModelId
  const platformDefaultModel = capabilitiesQuery.data?.defaultChatModel?.trim() ?? ''
  const platformDefaultEffort = capabilitiesQuery.data?.defaultChatEffort?.trim() ?? ''

  const sessionModelId = isExternal
    ? (sessionRecord?.preferred_external_model_id?.trim()
        || externalAgent?.preferredExternalModelId?.trim()
        || '')
    : (sessionRecord?.preferred_chat_model_id?.trim() ?? '')
  const sessionEffort = sessionRecord?.preferred_reasoning_effort?.trim() ?? ''
  const draftPair = !isExternal && !normalizedSessionId && normalizedBotId
    ? readComposerPairDraft(normalizedBotId)
    : null
  const usableDraftPair = draftPair && (
    models.length === 0
    || models.some((item) => item.id === draftPair.model_id || item.modelSlug === draftPair.model_id)
  )
    ? draftPair
    : null
  const seedModelId = isExternal || normalizedSessionId ? '' : (seedRecord?.model_id?.trim() ?? '')
  const seedEffort = isExternal || normalizedSessionId ? '' : (seedRecord?.reasoning_effort?.trim() ?? '')

  const directDefaultEntry = isDirectExternal
    ? (agentModelsQuery.data?.models ?? []).find((item) => item.default)
    : undefined

  const defaultModelId = isAcp
    ? (externalAgent?.acpCurrentModelId
        || sessionModelId
        || externalAgent?.draftModelId
        || models[0]?.id
        || '')
    : isDirectExternal
      ? (sessionModelId
          || externalAgent?.draftModelId
          || agentModelsQuery.data?.configured_model_id?.trim()
          || directDefaultEntry?.id?.trim()
          || models[0]?.id
          || '')
      : (sessionModelId
          || usableDraftPair?.model_id
          || seedModelId
          || botModelId
          || (botHasNoDefaultModel ? (platformDefaultModel || models[0]?.id || '') : ''))

  const defaultModelOption = defaultModelId
    ? (models.find((item) => item.id === defaultModelId || item.modelSlug === defaultModelId)
        ?? models[0]
        ?? null)
    : null

  const rawDefaultEffort = isAcp
    ? (externalAgent?.acpCurrentEffort || externalAgent?.draftReasoningEffort || '')
    : isDirectExternal
      ? (sessionEffort
          || externalAgent?.draftReasoningEffort
          || agentModelsQuery.data?.configured_reasoning_effort?.trim()
          || '')
      : (sessionEffort
          || (usableDraftPair
            ? usableDraftPair.reasoning_effort
            : (seedEffort || (botHasNoDefaultModel ? platformDefaultEffort : ''))))

  const defaultReasoningEffort = reconcileStoredEffort(
    rawDefaultEffort,
    defaultModelOption?.reasoning,
  )

  const resolvedDefaultModelId = defaultModelOption?.id ?? defaultModelId
  const hasExplicitDefault = Boolean(
    sessionModelId
    || usableDraftPair
    || seedModelId
    || (!isExternal && resolvedDefaultModelId && (botHasNoDefaultModel || resolvedDefaultModelId !== botModelId)),
  )
  const runtimeIdentity = `${normalizedBotId}:${normalizedSessionId ?? '__draft__'}:${isExternal ? (externalAgent?.botAgentId || 'ext') : 'native'}`
  const revisionRef = useRef<{ identity: string; revision: string }>({
    identity: runtimeIdentity,
    revision: '',
  })

  useEffect(() => {
    const serverRevision = sessionRecord?.model_preference_revision ?? ''
    if (revisionRef.current.identity !== runtimeIdentity) {
      revisionRef.current = { identity: runtimeIdentity, revision: serverRevision }
    } else if (serverRevision) {
      revisionRef.current.revision = serverRevision
    }
  }, [runtimeIdentity, sessionRecord?.model_preference_revision])

  const composerPair = useComposerPair({
    runtimeIdentity,
    defaultModelId: resolvedDefaultModelId,
    defaultReasoningEffort,
    carriesPlatformDefault: hasExplicitDefault,
    savePair:
      normalizedBotId && normalizedSessionId && !isAcp
        ? async (next) => {
            const expectedRevision =
              revisionRef.current.identity === runtimeIdentity
                ? revisionRef.current.revision || sessionRecord?.model_preference_revision || ''
                : sessionRecord?.model_preference_revision || ''
            const updated = await updatePreferenceMutation.mutateAsync({
              botId: normalizedBotId,
              sessionId: normalizedSessionId,
              preferredChatModelId: next.modelId || undefined,
              preferredReasoningEffort: next.reasoningEffort,
              expectedModelPreferenceRevision: expectedRevision,
              teamId,
            })
            if (updated.model_preference_revision) {
              revisionRef.current = {
                identity: runtimeIdentity,
                revision: updated.model_preference_revision,
              }
            }
            const nextModelId =
              (isExternal
                ? updated.preferred_external_model_id?.trim()
                : updated.preferred_chat_model_id?.trim())
              || next.modelId
            const savedEffortRaw = updated.preferred_reasoning_effort?.trim()
            return {
              modelId: nextModelId,
              reasoningEffort:
                savedEffortRaw !== undefined
                  ? normalizeReasoningEffortToken(savedEffortRaw)
                  : next.reasoningEffort,
              source: 'session',
            }
          }
        : undefined,
    onSaveError: (error) => {
      toastApiError(error, m.chat_modelSwitchFailed())
    },
  })

  const activeModel = isAcp ? defaultModelOption : models.find(
      (item) =>
        item.id === composerPair.pair.modelId || item.modelSlug === composerPair.pair.modelId,
    )
    ?? defaultModelOption

  const storedEffort = reconcileStoredEffort(
    composerPair.pair.reasoningEffort,
    activeModel?.reasoning,
  )
  const activeEffort = displayedEffort(isAcp ? defaultReasoningEffort : composerPair.pair.reasoningEffort, activeModel?.reasoning)

  function selectModel(modelId: string) {
    const target = models.find((item) => item.id === modelId)
    if (!target) return
    const nextEffort = reconcileStoredEffort(storedEffort, target.reasoning)
    if (isExternal && !normalizedSessionId) {
      externalAgent?.onSelectDraftModel(target.id, nextEffort)
    }
    if (isAcp) {
      if (normalizedSessionId) externalAgent?.onSelectLiveAcpModel(target.id)
      return
    }
    if (!isExternal && !normalizedSessionId && normalizedBotId) {
      writeComposerPairDraft(normalizedBotId, {
        model_id: target.id,
        reasoning_effort: nextEffort,
      })
    }
    void composerPair.selectPair({
      modelId: target.id,
      reasoningEffort: nextEffort,
      source: 'user',
    })
  }

  function selectModelAndEffort(modelId: string, reasoningEffort: string) {
    const target = models.find((item) => item.id === modelId)
    if (!target) return
    const nextEffort = reconcileStoredEffort(reasoningEffort, target.reasoning)
    if (isExternal && !normalizedSessionId) {
      externalAgent?.onSelectDraftModel(target.id, nextEffort)
    }
    if (isAcp) {
      if (normalizedSessionId) externalAgent?.onSelectLiveAcpModel(target.id, nextEffort)
      return
    }
    if (!isExternal && !normalizedSessionId && normalizedBotId) {
      writeComposerPairDraft(normalizedBotId, {
        model_id: target.id,
        reasoning_effort: nextEffort,
      })
    }
    void composerPair.selectPair({
      modelId: target.id,
      reasoningEffort: nextEffort,
      source: 'user',
    })
  }

  const isLoading = isAcp
    ? Boolean(externalAgent?.acpLoading)
    : isDirectExternal
      ? agentModelsQuery.isLoading
      : modelsQuery.isLoading

  const activeModelId = activeModel?.id ?? ''

  return {
    models,
    activeModel,
    activeModelManaged: isExternal ? false : activeModel?.providerManaged,
    activeEffort,
    pair: composerPair.pair,
    wireOptions: isAcp
      ? {}
      : isExternal
        ? composerPair.wireOptions
        : alignNativeWireOptions(composerPair.wireOptions, activeModelId, botModelId),
    isLoading,
    isExternalAgent: isExternal,
    selectModel,
    selectModelAndEffort,
    captureSend: isAcp
      ? () => ({ wire: {}, finish: () => {} })
      : isExternal
        ? composerPair.captureSend
        : () => {
            const captured = composerPair.captureSend()
            return {
              wire: alignNativeWireOptions(captured.wire, activeModelId, botModelId),
              finish: captured.finish,
            }
          },
  }
}
