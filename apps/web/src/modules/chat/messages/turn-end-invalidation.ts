import type { QueryClient } from '@tanstack/react-query'
import { getCurrentTeamId, sessionKeys } from '@/data'

export const TURN_END_FOLLOWUP_INVALIDATION_MS = 1500

export interface TurnEndInvalidator {
  notifyTurnEnded: (botId: string, sessionId: string, teamId?: string) => void
  dispose: () => void
}

const invalidatorsByClient = new WeakMap<QueryClient, TurnEndInvalidator>()

function invalidateSessionMeta(
  queryClient: QueryClient,
  teamId: string,
  botId: string,
  sessionId: string,
) {
  void queryClient.invalidateQueries({ queryKey: sessionKeys.status(teamId, botId, sessionId) })
  void queryClient.invalidateQueries({ queryKey: ['session-status', teamId, botId, sessionId] })
  void queryClient.invalidateQueries({ queryKey: ['context-lifecycle', botId, sessionId] })
}

/**
 * Returns a singleton turn-end invalidator per `QueryClient` so multiple mounted
 * chat panes never issue duplicate invalidation bursts.
 * Invalidates `session-status` and `context-lifecycle` immediately and again
 * after `1500ms` to capture async post-turn compaction / token accounting.
 */
export function getTurnEndInvalidator(
  queryClient: QueryClient,
  delayMs = TURN_END_FOLLOWUP_INVALIDATION_MS,
): TurnEndInvalidator {
  const existing = invalidatorsByClient.get(queryClient)
  if (existing) return existing

  const timers = new Map<string, ReturnType<typeof setTimeout>>()

  const invalidator: TurnEndInvalidator = {
    notifyTurnEnded(botId: string, sessionId: string, explicitTeamId?: string) {
      const bid = botId.trim()
      const sid = sessionId.trim()
      if (!bid || !sid) return

      const capturedTeamId = (explicitTeamId ?? getCurrentTeamId()).trim()
      invalidateSessionMeta(queryClient, capturedTeamId, bid, sid)

      const key = `${capturedTeamId}\u0000${bid}\u0000${sid}`
      const prev = timers.get(key)
      if (prev) clearTimeout(prev)

      const timer = setTimeout(() => {
        timers.delete(key)
        invalidateSessionMeta(queryClient, capturedTeamId, bid, sid)
      }, delayMs)
      timers.set(key, timer)
    },
    dispose() {
      for (const timer of timers.values()) clearTimeout(timer)
      timers.clear()
      invalidatorsByClient.delete(queryClient)
    },
  }

  invalidatorsByClient.set(queryClient, invalidator)
  return invalidator
}
