import type { ChatViewTarget } from './types'

export interface FirstSendEntry {
  readonly key: string
  readonly invocationId: string
  accepted: boolean
  readonly requestedWorkdirId: string
  sessionId: string
  workdirId: string
  resent: boolean
  revealed: boolean
}

export function firstSendKey(botId: string, viewId: string): string {
  return `${botId.trim()}:${viewId.trim()}`
}

export interface FirstSendTrackerOptions {
  onChange?: () => void
}

export function createFirstSendTracker(options: FirstSendTrackerOptions = {}) {
  const entries = new Map<string, FirstSendEntry>()
  const reveals = new Map<string, (sessionId: string) => void>()

  function emitChange() {
    options.onChange?.()
  }

  function entryForInvocation(invocationId: string): FirstSendEntry | undefined {
    const id = invocationId.trim()
    if (!id) return undefined
    for (const entry of entries.values()) {
      if (entry.invocationId === id) return entry
    }
    return undefined
  }

  function begin(
    target: ChatViewTarget,
    invocationId: string,
    requestedWorkdirId: string,
    reveal: (sessionId: string) => void,
  ) {
    const key = firstSendKey(target.botId, target.viewId)
    const previous = entries.get(key)
    if (previous) reveals.delete(previous.invocationId)
    const id = invocationId.trim()
    reveals.set(id, reveal)
    entries.set(key, {
      key,
      invocationId: id,
      accepted: false,
      requestedWorkdirId: requestedWorkdirId.trim(),
      sessionId: '',
      workdirId: '',
      resent: false,
      revealed: false,
    })
    emitChange()
  }

  function accept(invocationId: string) {
    const entry = entryForInvocation(invocationId)
    if (entry) {
      entry.accepted = true
      emitChange()
    }
  }

  function admit(invocationId: string, sessionId: string, workdirId = '') {
    const entry = entryForInvocation(invocationId)
    if (!entry || entry.sessionId) return
    entry.sessionId = sessionId.trim()
    entry.workdirId = workdirId.trim()
    emitChange()
  }

  function markResent(invocationId: string) {
    const entry = entryForInvocation(invocationId)
    if (entry) {
      entry.resent = true
      emitChange()
    }
  }

  function reveal(invocationId: string): boolean {
    const entry = entryForInvocation(invocationId)
    if (!entry || entry.revealed) return false
    entry.revealed = true
    const show = reveals.get(entry.invocationId)
    reveals.delete(entry.invocationId)
    show?.(entry.sessionId)
    emitChange()
    return true
  }

  function isRevealed(invocationId: string): boolean {
    return entryForInvocation(invocationId)?.revealed === true
  }

  function isAwaitingConfirmation(invocationId: string): boolean {
    const entry = entryForInvocation(invocationId)
    return !!entry && !entry.revealed
  }

  function isResent(invocationId: string): boolean {
    const entry = entryForInvocation(invocationId)
    return !!entry && entry.resent && !entry.revealed
  }

  function awaitingConfirmationIds(): string[] {
    return [...entries.values()].filter(entry => !entry.revealed).map(entry => entry.invocationId)
  }

  function isSessionTentative(sessionId: string): boolean {
    const id = sessionId.trim()
    if (!id) return false
    for (const entry of entries.values()) {
      if (entry.sessionId === id) return !entry.revealed
    }
    return false
  }

  function requestedWorkdirFor(invocationId: string): string {
    return entryForInvocation(invocationId)?.requestedWorkdirId ?? ''
  }

  function finish(invocationId: string) {
    const entry = entryForInvocation(invocationId)
    if (!entry) return
    reveals.delete(entry.invocationId)
    entries.delete(entry.key)
    emitChange()
  }

  function entryFor(target: Pick<ChatViewTarget, 'botId' | 'viewId'>): FirstSendEntry | undefined {
    const botId = target.botId?.trim() ?? ''
    const viewId = target.viewId?.trim() ?? ''
    if (!botId || !viewId) return undefined
    return entries.get(firstSendKey(botId, viewId))
  }

  function reset() {
    entries.clear()
    reveals.clear()
    emitChange()
  }

  return {
    begin,
    accept,
    admit,
    markResent,
    reveal,
    isRevealed,
    isAwaitingConfirmation,
    isResent,
    awaitingConfirmationIds,
    isSessionTentative,
    requestedWorkdirFor,
    entryForInvocation,
    finish,
    entryFor,
    reset,
  }
}

export type FirstSendTracker = ReturnType<typeof createFirstSendTracker>
