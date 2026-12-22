import type { TranscriptController } from '@memohai/core/chat-engine'
import { useEffect, useState } from 'react'
import { createStore, useStore, type StoreApi } from 'zustand'
import { registerPageLeaveGuard } from '@/infra/page-leave'

export interface UserEditDraftState {
  turnId: string
  text: string
  originalText: string
}

interface EditState {
  draftsByTurnId: Record<string, UserEditDraftState>
  activeTurnId: string | null
  pending: { turnId: string } | null
}

const createDraftStore = () => createStore<EditState>(() => ({
  draftsByTurnId: {},
  activeTurnId: null,
  pending: null,
}))

// The runtime owns one controller per bot/session and drops it on eviction or
// account reset. A temporary pane unmount must not discard an unfinished edit.
const byTranscript = new WeakMap<TranscriptController, StoreApi<EditState>>()

function isDirty(state: EditState) {
  return Object.values(state.draftsByTurnId).some(draft => draft.text !== draft.originalText)
}

export function hasUnsavedMessageEdits(transcript: TranscriptController) {
  const store = byTranscript.get(transcript)
  return Boolean(store && isDirty(store.getState()))
}

export function forgetMessageEdits(transcript: TranscriptController) {
  byTranscript.delete(transcript)
}

function storeFor(transcript: TranscriptController) {
  const existing = byTranscript.get(transcript)
  if (existing) return existing
  const store = createDraftStore()
  byTranscript.set(transcript, store)
  return store
}

export function useUserEditDraft(transcript?: TranscriptController | null) {
  const [local] = useState(createDraftStore)
  const store = transcript ? storeFor(transcript) : local
  const { draftsByTurnId, activeTurnId, pending } = useStore(store)

  useEffect(() => registerPageLeaveGuard(() => isDirty(store.getState())), [store])

  function beginEdit(turnId: string, currentText: string): void {
    const id = turnId.trim()
    if (!id) return
    store.setState((state) => ({
      activeTurnId: id,
      draftsByTurnId: {
        ...state.draftsByTurnId,
        [id]: state.draftsByTurnId[id] ?? { turnId: id, text: currentText, originalText: currentText },
      },
    }))
  }

  function updateEditText(turnId: string, text: string): void {
    const id = turnId.trim()
    if (!id) return
    store.setState((state) => {
      const existing = state.draftsByTurnId[id]
      if (!existing) return state
      return {
        draftsByTurnId: { ...state.draftsByTurnId, [id]: { ...existing, text } },
      }
    })
  }

  function cancelEdit(turnId?: string): void {
    const id = (turnId ?? activeTurnId ?? '').trim()
    if (!id) return
    store.setState((state) => {
      const next = { ...state.draftsByTurnId }
      delete next[id]
      return { draftsByTurnId: next, activeTurnId: state.activeTurnId === id ? null : state.activeTurnId }
    })
  }

  function clearAllEdits(): void {
    store.setState({ draftsByTurnId: {}, activeTurnId: null })
  }

  function beginSubmission(turnId: string, editing: boolean) {
    const state = store.getState()
    if (state.pending) return
    const submitted = editing ? state.draftsByTurnId[turnId] : undefined
    const attempt = { turnId }
    store.setState({ pending: attempt })
    return (accepted: boolean) => {
      const current = store.getState()
      if (current.pending !== attempt) return
      if (accepted && submitted && current.draftsByTurnId[turnId] === submitted) cancelEdit(turnId)
      store.setState({ pending: null })
    }
  }

  function getEditDraft(turnId: string): UserEditDraftState | null {
    const id = turnId.trim()
    return id ? (draftsByTurnId[id] ?? null) : null
  }

  const activeDraft = activeTurnId ? (draftsByTurnId[activeTurnId] ?? null) : null

  return {
    activeTurnId,
    activeDraft,
    pendingTurn: pending?.turnId ?? null,
    beginSubmission,
    draftsByTurnId,
    beginEdit,
    updateEditText,
    cancelEdit,
    clearAllEdits,
    getEditDraft,
    isEditing: (turnId: string) => Boolean(turnId.trim() && draftsByTurnId[turnId.trim()]),
  }
}
