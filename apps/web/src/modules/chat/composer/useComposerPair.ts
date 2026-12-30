import { useEffect, useRef, useState } from 'react'
import { createComposerPairSync } from '@memohai/core/chat-engine'
import { COMPOSER_PAIR_DRAFT_PREFIX } from '@/data'
import { safeLocalGet, safeLocalRemove, safeLocalSet } from '@/infra/tab-storage'

export interface ComposerPairDraft {
  readonly model_id: string
  readonly reasoning_effort: string
}

export function composerPairDraftKey(botId: string): string {
  return `${COMPOSER_PAIR_DRAFT_PREFIX}${botId.trim()}`
}

/**
 * Per-bot unsent (model, reasoning_effort) draft stored in localStorage.
 * Consumed only when a first message succeeds and creates a server session;
 * preserved across reloads, switching to historical sessions, and failed sends.
 */
export function readComposerPairDraft(botId: string): ComposerPairDraft | null {
  const normalized = botId.trim()
  if (!normalized) return null
  const raw = safeLocalGet(composerPairDraftKey(normalized))
  if (!raw) return null
  try {
    const parsed = JSON.parse(raw) as { model_id?: unknown; reasoning_effort?: unknown } | null
    const modelId = typeof parsed?.model_id === 'string' ? parsed.model_id.trim() : ''
    if (!modelId) return null
    const reasoningEffort = typeof parsed?.reasoning_effort === 'string' ? parsed.reasoning_effort.trim() : ''
    return { model_id: modelId, reasoning_effort: reasoningEffort }
  } catch {
    return null
  }
}

export function writeComposerPairDraft(botId: string, draft: ComposerPairDraft): void {
  const normalized = botId.trim()
  const modelId = draft.model_id.trim()
  if (!normalized || !modelId) return
  safeLocalSet(
    composerPairDraftKey(normalized),
    JSON.stringify({
      model_id: modelId,
      reasoning_effort: draft.reasoning_effort.trim(),
    }),
  )
}

export function clearComposerPairDraft(botId: string): void {
  const normalized = botId.trim()
  if (!normalized) return
  safeLocalRemove(composerPairDraftKey(normalized))
}

export type ComposerPairSource = 'default' | 'session' | 'user'

export interface ComposerPairValue {
  modelId: string
  reasoningEffort: string
  source: ComposerPairSource
}

export interface ComposerPairWireOptions {
  model_id?: string
  reasoning_effort?: string
}

export interface UseComposerPairOptions {
  runtimeIdentity: string
  defaultModelId?: string
  defaultReasoningEffort?: string
  /**
   * When true, even a `default` source carries the platform default model/effort
   * on the first send wire payload.
   */
  carriesPlatformDefault?: boolean
  loadPair?: () => Promise<ComposerPairValue>
  savePair?: (value: ComposerPairValue) => Promise<ComposerPairValue>
  onSaveError?: (error: unknown) => void
}

export function buildComposerPairWirePayload(
  pair: ComposerPairValue,
  carriesPlatformDefault = false,
): ComposerPairWireOptions {
  const shouldSend = pair.source === 'user' || pair.source === 'session' || carriesPlatformDefault
  if (!shouldSend) return {}
  const wire: ComposerPairWireOptions = {}
  const modelId = pair.modelId.trim()
  const effort = pair.reasoningEffort.trim()
  if (modelId) wire.model_id = modelId
  if (effort) wire.reasoning_effort = effort
  return wire
}

interface ScopedOverrideState {
  identity: string
  override: ComposerPairValue | null
}

export function useComposerPair(options: UseComposerPairOptions) {
  const {
    runtimeIdentity,
    defaultModelId = '',
    defaultReasoningEffort = '',
    carriesPlatformDefault = false,
    loadPair,
    savePair,
    onSaveError,
  } = options

  const [overrideState, setOverrideState] = useState<ScopedOverrideState>({
    identity: runtimeIdentity,
    override: null,
  })
  const [refreshing, setRefreshing] = useState(false)

  const pair: ComposerPairValue = overrideState.identity === runtimeIdentity && overrideState.override !== null
    ? overrideState.override
    : {
        modelId: defaultModelId,
        reasoningEffort: defaultReasoningEffort,
        source: 'default',
      }

  const pairRef = useRef(pair)
  const [sync] = useState(() =>
    createComposerPairSync({
      onRefreshingChange: (next) => setRefreshing(next),
    }),
  )

  useEffect(() => {
    pairRef.current = {
      modelId: pair.modelId,
      reasoningEffort: pair.reasoningEffort,
      source: pair.source,
    }
  }, [pair.modelId, pair.reasoningEffort, pair.source])

  const prevIdentityRef = useRef(runtimeIdentity)
  useEffect(() => {
    if (prevIdentityRef.current === runtimeIdentity) return
    prevIdentityRef.current = runtimeIdentity
    sync.invalidate()
  }, [runtimeIdentity, sync])

  async function refresh(): Promise<void> {
    if (!loadPair) return
    const targetIdentity = runtimeIdentity
    await sync.refresh(
      () => loadPair(),
      (loaded) => {
        pairRef.current = loaded
        setOverrideState({ identity: targetIdentity, override: loaded })
      },
    )
  }

  function selectPair(next: { modelId: string; reasoningEffort: string; source?: ComposerPairSource }) {
    const targetIdentity = runtimeIdentity
    const updated: ComposerPairValue = {
      modelId: next.modelId,
      reasoningEffort: next.reasoningEffort,
      source: next.source ?? 'user',
    }
    pairRef.current = updated
    setOverrideState({
      identity: targetIdentity,
      override: updated.source === 'default' ? null : updated,
    })

    if (!savePair) return Promise.resolve()
    return sync.write(
      async () => pairRef.current,
      (current) => savePair(current),
      (saved) => {
        pairRef.current = saved
        setOverrideState({
          identity: targetIdentity,
          override: saved.source === 'default' ? null : saved,
        })
      },
      (error) => onSaveError?.(error),
    )
  }

  /**
   * Captures the current wire payload and holds a read barrier on `ComposerPairSync`
   * so concurrent refreshes cannot overwrite the pair while a send is in flight.
   */
  function captureSend(): {
    wire: ComposerPairWireOptions
    finish: (confirmed: boolean) => void
  } {
    const finish = sync.beginSend()
    const wire = buildComposerPairWirePayload(pair, carriesPlatformDefault)
    return { wire, finish }
  }

  const wireOptions = buildComposerPairWirePayload(pair, carriesPlatformDefault)

  return {
    pair,
    wireOptions,
    refreshing,
    refresh,
    selectPair,
    captureSend,
  }
}
