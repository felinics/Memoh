import type { RuntimeCurrentRunView, UIUserInput } from '@memohai/core/chat-engine'
import { createStore, useStore, type StoreApi } from 'zustand'

export interface UserInputDraft {
  readonly answersById: Readonly<Record<string, string>>
  readonly selectedById: Readonly<Record<string, string[]>>
}

const newDraft = () => createStore<UserInputDraft>(() => ({ answersById: {}, selectedById: {} }))
const readOnly = newDraft()
const byQuestion = new WeakMap<UIUserInput, StoreApi<UserInputDraft>>()

export function useUserInputDraft(question: UIUserInput) {
  const store = byQuestion.get(question)
  return { draft: useStore(store ?? readOnly), updateDraft: store?.setState }
}

// Submitting and cancelling optimistically hide the form. Keep the answers
// until the server retires the question, even across a socket reconnect.
export function createQuestionDrafts() {
  const sessions = new Map<string, Map<string, StoreApi<UserInputDraft>>>()

  function observe(sessionId: string, run: RuntimeCurrentRunView | null) {
    const previous = sessions.get(sessionId)
    sessions.delete(sessionId)
    if (!run?.run_id || (run.status !== 'running' && run.status !== 'waiting_decision')) return
    for (const message of run.messages) {
      if (message.type !== 'tool') continue
      const request = message.user_input
      if (!request?.user_input_id || request.status !== 'pending' || request.can_respond !== true) continue
      const key = JSON.stringify([run.run_id, message.tool_call_id, request.user_input_id, request.questions])
      const draft = previous?.get(key) ?? newDraft()
      const active = sessions.get(sessionId) ?? new Map<string, StoreApi<UserInputDraft>>()
      active.set(key, draft)
      sessions.set(sessionId, active)
      byQuestion.set(request, draft)
    }
  }

  return {
    observe,
    forget: (sessionId: string) => sessions.delete(sessionId),
    reset: () => sessions.clear(),
  }
}
