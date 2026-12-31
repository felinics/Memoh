import { useEffect, useRef, useState } from 'react'

export interface ComposerPrefillRequest {
  requestId: string
  botId?: string
  text: string
  openNewDraftIfNeeded?: boolean
}

export interface PendingPrefillConfirmation {
  request: ComposerPrefillRequest
  currentDraft: string
  verify?: (apply: () => void) => void
}

export interface UseComposerPrefillOptions {
  request: ComposerPrefillRequest | null
  currentBotId: string | null
  currentDraft: string
  hasActiveSession: boolean
  applyDraft: (text: string) => void
  openNewDraft?: (botId: string) => void
  onConsumed?: (requestId: string) => void
}

/**
 * Unified composer prefill consumer + resolver:
 * - Deduplicates by `handledRequestId` so a single request never loops or opens multiple drafts.
 * - Replaces directly only when the composer is empty, already has the exact same text,
 *   or still holds the previous prefill text.
 * - Otherwise preserves user-authored draft text and surfaces `pendingConfirmation`.
 */
export function useComposerPrefill(options: UseComposerPrefillOptions) {
  const {
    request,
    currentBotId,
    currentDraft,
    hasActiveSession,
    applyDraft,
    openNewDraft,
    onConsumed,
  } = options

  const [pendingConfirmation, setPendingConfirmation] = useState<PendingPrefillConfirmation | null>(null)
  const handledRequestIdRef = useRef<string | null>(null)
  const lastPrefilledTextRef = useRef<string | null>(null)

  const currentDraftRef = useRef(currentDraft)
  const hasActiveSessionRef = useRef(hasActiveSession)
  const applyDraftRef = useRef(applyDraft)
  const openNewDraftRef = useRef(openNewDraft)
  const onConsumedRef = useRef(onConsumed)

  useEffect(() => {
    currentDraftRef.current = currentDraft
    hasActiveSessionRef.current = hasActiveSession
    applyDraftRef.current = applyDraft
    openNewDraftRef.current = openNewDraft
    onConsumedRef.current = onConsumed
  }, [currentDraft, hasActiveSession, applyDraft, openNewDraft, onConsumed])

  useEffect(() => {
    if (!request) return
    const reqId = request.requestId.trim()
    if (!reqId || handledRequestIdRef.current === reqId) return
    if (request.botId && currentBotId && request.botId.trim() !== currentBotId.trim()) return

    handledRequestIdRef.current = reqId

    if (request.openNewDraftIfNeeded && hasActiveSessionRef.current) {
      const targetBot = (request.botId || currentBotId || '').trim()
      if (targetBot) {
        openNewDraftRef.current?.(targetBot)
      }
    }

    offer({ ...request, requestId: reqId })
  }, [request, currentBotId])

  // Personalized prompts belong only to the mounted composer. They never
  // enter the cross-page queue used for opening an app from Settings.
  function offer(request: ComposerPrefillRequest, verify?: PendingPrefillConfirmation['verify']) {
    const existing = currentDraftRef.current
    const canReplaceDirectly =
      !existing.trim()
      || existing === request.text
      || (lastPrefilledTextRef.current !== null && existing === lastPrefilledTextRef.current)

    if (canReplaceDirectly) {
      lastPrefilledTextRef.current = request.text
      applyDraftRef.current(request.text)
      if (!verify) onConsumedRef.current?.(request.requestId)
      return
    }

    setPendingConfirmation({
      request,
      currentDraft: existing,
      verify,
    })
  }

  function confirmReplace(): void {
    if (!pendingConfirmation) return
    const { request: pending, currentDraft: original, verify } = pendingConfirmation
    setPendingConfirmation(null)
    function replace() {
      if (currentDraftRef.current !== original) return
      lastPrefilledTextRef.current = pending.text
      applyDraftRef.current(pending.text)
    }
    if (verify) {
      verify(replace)
      return
    }
    replace()
    onConsumedRef.current?.(pending.requestId)
  }

  function dismissConfirmation(): void {
    if (!pendingConfirmation) return
    const reqId = pendingConfirmation.request.requestId
    setPendingConfirmation(null)
    if (!pendingConfirmation.verify) onConsumedRef.current?.(reqId)
  }

  return {
    offer,
    pendingConfirmation,
    confirmReplace,
    dismissConfirmation,
  }
}
