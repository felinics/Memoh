import { COMPOSER_PAIR_DRAFT_PREFIX } from '@/data'
import { safeLocalGet, safeLocalSet } from '@/infra/tab-storage'

interface ComposerPairDraft {
  readonly model_id: string
  readonly reasoning_effort: string
}

// Retain the existing storage format across reloads and failed first sends.
export function readComposerPairDraft(scope: string): ComposerPairDraft | null {
  const raw = safeLocalGet(`${COMPOSER_PAIR_DRAFT_PREFIX}${scope}`)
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

export function writeComposerPairDraft(scope: string, draft: ComposerPairDraft): void {
  safeLocalSet(`${COMPOSER_PAIR_DRAFT_PREFIX}${scope}`, JSON.stringify(draft))
}
