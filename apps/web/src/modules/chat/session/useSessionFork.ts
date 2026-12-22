import { useEffect, useRef, useState } from 'react'

export interface ForkSessionResult {
  id: string
  bot_id: string
  forked_from_session_id?: string
  forked_from_turn_id?: string
  [key: string]: unknown
}

export interface ForkAnchor {
  sourceSessionId: string
  sourceTurnId: string
}

export function hasForkedFromMetadata(metadata: Record<string, unknown> | undefined): boolean {
  const forkedFrom = metadata?.forked_from
  return Boolean(forkedFrom && typeof forkedFrom === 'object' && !Array.isArray(forkedFrom))
}

export function extractForkAnchorFromMetadata(metadata: Record<string, unknown> | undefined): string | null {
  const forkedFrom = metadata?.forked_from
  if (!forkedFrom || typeof forkedFrom !== 'object' || Array.isArray(forkedFrom)) return null
  const record = forkedFrom as Record<string, unknown>
  // `fork_message_id` is the copied assistant message id in the forked session
  // (never fall back to `message_id`, which belongs to the source session).
  const candidate = record.fork_message_id ?? record.fork_turn_id
  return typeof candidate === 'string' && candidate.trim() ? candidate.trim() : null
}

export interface UseSessionForkDeps {
  getUserScopeGeneration: () => number | string
  forkSessionTurn: (botId: string, sessionId: string, turnId: string) => Promise<ForkSessionResult>
  prefetchSessionHistory: (botId: string, sessionId: string) => Promise<void>
  activateForkedSession: (botId: string, session: ForkSessionResult) => void
  onError?: (error: unknown) => void
}

function forkKey(botId: string, sessionId: string, turnId: string): string {
  return `${botId.trim()}\u0000${sessionId.trim()}\u0000${turnId.trim()}`
}

export function useSessionFork(deps: UseSessionForkDeps) {
  const [forkingTurns, setForkingTurns] = useState<ReadonlySet<string>>(() => new Set())
  const [forkAnchorsBySession, setForkAnchorsBySession] = useState<Record<string, ForkAnchor>>({})
  const inFlightKeysRef = useRef(new Set<string>())
  const anchorsRef = useRef(forkAnchorsBySession)
  const depsRef = useRef(deps)

  useEffect(() => {
    depsRef.current = deps
  }, [deps])

  function isForkingTurn(botId: string, sessionId: string, turnId: string): boolean {
    return forkingTurns.has(forkKey(botId, sessionId, turnId))
  }

  async function forkTurn(
    botId: string,
    sessionId: string,
    turnId: string,
  ): Promise<ForkSessionResult | null> {
    const bid = botId.trim()
    const sid = sessionId.trim()
    const tid = turnId.trim()
    if (!bid || !sid || !tid) return null

    const key = forkKey(bid, sid, tid)
    if (inFlightKeysRef.current.has(key)) {
      return null
    }

    const generation = depsRef.current.getUserScopeGeneration()
    inFlightKeysRef.current.add(key)
    setForkingTurns((prev) => new Set(prev).add(key))

    try {
      const forked = await depsRef.current.forkSessionTurn(bid, sid, tid)
      if (generation !== depsRef.current.getUserScopeGeneration()) return null

      await depsRef.current.prefetchSessionHistory(bid, forked.id)
      if (generation !== depsRef.current.getUserScopeGeneration()) return null

      const nextAnchor: ForkAnchor = {
        sourceSessionId: forked.forked_from_session_id || sid,
        sourceTurnId: forked.forked_from_turn_id || tid,
      }
      anchorsRef.current = {
        ...anchorsRef.current,
        [forked.id]: nextAnchor,
      }
      setForkAnchorsBySession(anchorsRef.current)
      depsRef.current.activateForkedSession(bid, forked)
      return forked
    } catch (error) {
      if (generation === depsRef.current.getUserScopeGeneration()) {
        depsRef.current.onError?.(error)
      }
      return null
    } finally {
      inFlightKeysRef.current.delete(key)
      setForkingTurns((prev) => {
        if (!prev.has(key)) return prev
        const next = new Set(prev)
        next.delete(key)
        return next
      })
    }
  }

  function registerForkAnchor(sessionId: string, anchor: ForkAnchor): void {
    const sid = sessionId.trim()
    if (!sid) return
    anchorsRef.current = {
      ...anchorsRef.current,
      [sid]: anchor,
    }
    setForkAnchorsBySession(anchorsRef.current)
  }

  function updateForkAnchorForReplacedMessage(
    sourceSessionId: string,
    oldTurnId: string,
    newTurnId: string,
  ): () => void {
    const sid = sourceSessionId.trim()
    const fromId = oldTurnId.trim()
    const toId = newTurnId.trim()
    if (!sid || !fromId || !toId || fromId === toId) {
      return () => {}
    }

    const previousSnapshot = anchorsRef.current
    const next: Record<string, ForkAnchor> = {}
    let changed = false

    for (const [childSessionId, anchor] of Object.entries(previousSnapshot)) {
      if (anchor.sourceSessionId === sid && anchor.sourceTurnId === fromId) {
        next[childSessionId] = { ...anchor, sourceTurnId: toId }
        changed = true
      } else {
        next[childSessionId] = anchor
      }
    }

    if (!changed) return () => {}

    anchorsRef.current = next
    setForkAnchorsBySession(next)

    return () => {
      anchorsRef.current = previousSnapshot
      setForkAnchorsBySession(previousSnapshot)
    }
  }

  return {
    forkingTurns,
    forkAnchorsBySession,
    isForkingTurn,
    forkTurn,
    registerForkAnchor,
    updateForkAnchorForReplacedMessage,
  }
}
