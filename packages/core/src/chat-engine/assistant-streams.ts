import type { ChatAssistantTurn } from './types'

export interface AssistantStream {
  readonly invocationId: string
  readonly runId: string
  readonly assistantTurn: ChatAssistantTurn
  readonly replacesTurn: boolean
  readonly botId: string
  readonly sessionId: string
  readonly composerScope: string
  readonly viewId: string
  readonly stopping: boolean
}

export interface AcceptedRun {
  readonly invocationId: string
  readonly runId: string
  readonly botId: string
  readonly sessionId: string
  readonly abortRequested: boolean
}

interface PendingAssistantStream extends AssistantStream {
  sessionId: string
  runId: string
  stopping: boolean
  onModelPreferenceSettled?: () => void
  resolve: () => void
  reject: (error: Error) => void
}

export interface StreamIdentity {
  run_id?: string
  invocation_id?: string
  session_id?: string
}

export interface TrackAssistantStreamInput {
  onModelPreferenceSettled?: () => void
  invocationId: string
  assistantTurn: ChatAssistantTurn
  replacesTurn?: boolean
  botId: string
  sessionId: string
  composerScope?: string
  viewId?: string
}

export interface AssistantStreamRegistryDeps {
  finishAssistantTurn: (turn: ChatAssistantTurn) => void
  onChange?: () => void
}

export function createAssistantStreamRegistry({ finishAssistantTurn, onChange }: AssistantStreamRegistryDeps) {
  const streams = new Map<string, PendingAssistantStream>()
  const invocationIdsByRunId = new Map<string, string>()
  const runIdsByInvocation = new Map<string, string>()
  const abortRequestedInvocations = new Map<string, {
    botId: string
    sessionId: string
  }>()
  const createdSessionsByInvocation = new Map<string, string>()

  function emitChange() {
    onChange?.()
  }

  function activeStreams(): PendingAssistantStream[] {
    return [...streams.values()]
  }

  function activeUnboundInvocationIds(botId: string | null | undefined, composerScope?: string): string[] {
    const bid = (botId ?? '').trim()
    const scope = composerScope?.trim()
    if (!bid) return []
    return activeStreams()
      .filter(stream => stream.botId === bid
        && !stream.sessionId
        && (!scope || stream.composerScope === scope))
      .map(stream => stream.invocationId)
  }

  function assistantStreamsForSession(
    botId: string | null | undefined,
    targetSessionId: string | null | undefined,
  ): AssistantStream[] {
    const bid = (botId ?? '').trim()
    const sid = (targetSessionId ?? '').trim()
    if (!bid || !sid) return []
    return activeStreams().filter(stream => stream.botId === bid && stream.sessionId === sid)
  }

  function invocationIdForEvent(event: StreamIdentity): string {
    const runId = (event.run_id ?? '').trim()
    if (runId) {
      const known = invocationIdsByRunId.get(runId)
      if (known) return known
    }
    const invocationId = (event.invocation_id ?? '').trim()
    if (invocationId) return invocationId
    return runId
  }

  function trackAssistantStream(input: TrackAssistantStreamInput): Promise<void> {
    return new Promise<void>((resolve, reject) => {
      const id = input.invocationId.trim()
      if (!id) {
        reject(new Error('invocation_id is required'))
        return
      }
      if (streams.has(id)) {
        reject(new Error(`invocation_id ${id} is already active`))
        return
      }
      streams.set(id, {
        invocationId: id,
        runId: '',
        assistantTurn: input.assistantTurn,
        replacesTurn: input.replacesTurn ?? false,
        botId: input.botId,
        sessionId: input.sessionId.trim(),
        composerScope: input.composerScope?.trim() || 'chat',
        viewId: input.viewId?.trim() || 'chat',
        stopping: false,
        onModelPreferenceSettled: input.onModelPreferenceSettled,
        resolve,
        reject,
      })
      emitChange()
    })
  }

  function bindRunId(
    invocationId: string,
    runId: string,
    turnId: string,
  ): AcceptedRun | undefined {
    const invocation = invocationId.trim()
    const run = runId.trim()
    const turn = turnId.trim()
    if (!invocation || !run || !turn) return undefined
    const stream = streams.get(invocation)
    if (stream) {
      if (!stream.runId) stream.runId = run
      stream.assistantTurn.turnId = turn
      stream.assistantTurn.runtimeRunId = run
      invocationIdsByRunId.set(run, invocation)
      runIdsByInvocation.set(invocation, run)
      emitChange()
    }
    const deferredAbort = abortRequestedInvocations.get(invocation)
    const abortRequested = abortRequestedInvocations.delete(invocation)
    return {
      invocationId: invocation,
      runId: run,
      botId: stream?.botId ?? deferredAbort?.botId ?? '',
      sessionId: stream?.sessionId ?? deferredAbort?.sessionId ?? '',
      abortRequested,
    }
  }

  function settleModelPreference(event: StreamIdentity) {
    const stream = streams.get(event.invocation_id?.trim() || '')
    if (!stream?.runId || stream.runId !== event.run_id || stream.sessionId !== event.session_id) return
    const notify = stream.onModelPreferenceSettled
    stream.onModelPreferenceSettled = undefined
    notify?.()
  }

  function requestAbort(invocationId: string): string {
    const invocation = invocationId.trim()
    if (!invocation) return ''
    const runId = runIdsByInvocation.get(invocation) ?? ''
    if (runId) return runId
    const stream = streams.get(invocation)
    abortRequestedInvocations.set(invocation, {
      botId: stream?.botId ?? '',
      sessionId: stream?.sessionId ?? '',
    })
    return ''
  }

  function markStopping(invocationId: string): boolean {
    const stream = streams.get(invocationId.trim())
    if (!stream || stream.stopping) return false
    stream.stopping = true
    emitChange()
    return true
  }

  function clearStopping(invocationId: string) {
    const stream = streams.get(invocationId.trim())
    if (stream) {
      stream.stopping = false
      emitChange()
    }
  }

  function getAssistantStream(invocationId: string): AssistantStream | undefined {
    return streams.get(invocationId.trim())
  }

  function finishAssistantStream(invocationId: string): PendingAssistantStream | undefined {
    const stream = streams.get(invocationId.trim())
    if (!stream) return undefined
    streams.delete(stream.invocationId)
    if (!activeStreams().some(active => active.assistantTurn === stream.assistantTurn)) {
      finishAssistantTurn(stream.assistantTurn)
    }
    emitChange()
    return stream
  }

  function resolveAssistantStream(invocationId: string) {
    finishAssistantStream(invocationId)?.resolve()
  }

  function rejectAssistantStream(invocationId: string, error: Error) {
    finishAssistantStream(invocationId)?.reject(error)
  }

  function discardAssistantStream(invocationId: string) {
    finishAssistantStream(invocationId)?.resolve()
  }

  function rejectAllStreams(error: Error) {
    for (const stream of activeStreams()) {
      rejectAssistantStream(stream.invocationId, error)
    }
  }

  function recordCreatedSession(invocationId: string, targetSessionId: string): string {
    const id = invocationId.trim()
    const sid = targetSessionId.trim()
    if (!id || !sid) return ''
    const stream = streams.get(id)
    const canonicalSessionId = createdSessionsByInvocation.get(id) || stream?.sessionId || sid
    if (stream && !stream.sessionId) {
      stream.sessionId = canonicalSessionId
      emitChange()
    }
    if (!createdSessionsByInvocation.has(id)) createdSessionsByInvocation.set(id, canonicalSessionId)
    return canonicalSessionId
  }

  function createdSessionIdForInvocation(invocationId: string): string {
    return createdSessionsByInvocation.get(invocationId.trim()) ?? ''
  }

  return {
    activeUnboundInvocationIds,
    assistantStreamsForSession,
    invocationIdForEvent,
    trackAssistantStream,
    bindRunId,
    settleModelPreference,
    requestAbort,
    markStopping,
    clearStopping,
    getAssistantStream,
    resolveAssistantStream,
    rejectAssistantStream,
    discardAssistantStream,
    rejectAllStreams,
    recordCreatedSession,
    createdSessionIdForInvocation,
  }
}

export type AssistantStreamRegistry = ReturnType<typeof createAssistantStreamRegistry>
