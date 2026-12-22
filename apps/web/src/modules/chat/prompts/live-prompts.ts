import {
  runOwnsTurn,
  type ChatMessage,
  type ChatViewTarget,
  type RuntimeCurrentRunView,
  type UIToolApproval,
  type UIUserInput,
} from '@memohai/core/chat-engine'
import { createStore, useStore } from 'zustand'

// History can contain a pending request long after its run ended. Only the
// current socket's snapshot and contiguous updates can make it actionable.
export function createLivePrompts() {
  const store = createStore<ReadonlyMap<string, RuntimeCurrentRunView>>(() => new Map())

  function update(sessionId: string, run: RuntimeCurrentRunView | null) {
    const active = run?.run_id && (run.status === 'running' || run.status === 'waiting_decision')
      && run.messages.some((msg) => msg.type === 'tool'
        && (msg.approval?.status === 'pending' || msg.user_input?.status === 'pending'))
    const previous = store.getState()
    if (!active && !previous.has(sessionId)) return
    const next = new Map(previous)
    if (run && active) next.set(sessionId, run)
    else next.delete(sessionId)
    store.setState(next, true)
  }

  // Recheck the exact option or question displayed at click time. A fresh
  // snapshot can replace its permissions without changing the decision ID.
  function owns(target: ChatViewTarget | undefined, request: UIToolApproval | UIUserInput) {
    const run = store.getState().get(target?.sessionId ?? '')
    return request.status === 'pending' && run?.messages.some((msg) => msg.type === 'tool' && (
      'approval_id' in request
        ? msg.approval === request && request.can_approve === true
        : msg.user_input === request && request.can_respond === true
    ))
  }

  return { store, update, owns, clear: () => store.setState(new Map(), true) }
}

function turnMatchesLiveRun(turn: ChatMessage, run: RuntimeCurrentRunView | undefined): boolean {
  if (!run || turn.role !== 'assistant') return false
  if (turn.runtimeRunId) return turn.runtimeRunId === run.run_id
  return Boolean(turn.turnId && runOwnsTurn(run, turn.turnId))
}

export function useLivePromptMessages(
  live: ReturnType<typeof createLivePrompts>,
  sessionId: string | null,
  messages: readonly ChatMessage[],
): readonly ChatMessage[] {
  const run = useStore(live.store, (state) => sessionId ? state.get(sessionId) : undefined)
  let output: ChatMessage[] | undefined
  for (const [index, turn] of messages.entries()) {
    if (turn.role !== 'assistant' || !turn.messages.some((block) => block.type === 'tool'
      && (block.approval?.status === 'pending' || block.userInput?.status === 'pending'))) continue

    const matchedRun = turnMatchesLiveRun(turn, run) ? run : undefined
    const blocks = turn.messages.map((block) => {
      if (block.type !== 'tool') return block
      const tool = matchedRun
        ? matchedRun.messages.find((msg) => msg.type === 'tool' && msg.tool_call_id === block.toolCallId)
        : undefined
      const approval = tool?.type === 'tool' ? tool.approval : undefined
      const question = tool?.type === 'tool' ? tool.user_input : undefined
      return {
        ...block,
        approval: block.approval?.status !== 'pending' ? block.approval
          : approval?.approval_id && approval.approval_id === block.approval.approval_id && approval.can_approve === true
            ? approval : { ...block.approval, can_approve: false },
        userInput: block.userInput?.status !== 'pending' ? block.userInput
          : question?.user_input_id && question.user_input_id === block.userInput.user_input_id && question.can_respond === true
            ? question : { ...block.userInput, can_respond: false },
      }
    })
    output ??= [...messages]
    output[index] = { ...turn, messages: blocks }
  }
  return output ?? messages
}
