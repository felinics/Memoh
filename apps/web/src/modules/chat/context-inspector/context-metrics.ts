import { useQuery } from '@tanstack/react-query'

export const CONTEXT_LIFECYCLE_GC_TIME_MS = 60_000
export const CONTEXT_LIFECYCLE_INITIAL_LIMIT = 50
export const CONTEXT_LIFECYCLE_EXPANDED_LIMIT = 200

export type ContextCategoryKey = 'system' | 'tools' | 'memory' | 'history' | 'attachments' | 'other'

export interface ContextCategorySegment {
  key: ContextCategoryKey
  tokens: number
  ratio: number
}

export interface ContextUsageInput {
  contextWindow: number
  systemTokens?: number
  toolsTokens?: number
  memoryTokens?: number
  historyTokens?: number
  attachmentsTokens?: number
  otherTokens?: number
}

export interface ContextUsageMetrics {
  contextWindow: number
  usedTokens: number
  remainingTokens: number
  utilizationRatio: number
  pressure: 'normal' | 'warning' | 'critical'
  segments: ContextCategorySegment[]
}

function safeNonNegative(value: number | undefined): number {
  if (typeof value !== 'number' || !Number.isFinite(value) || value < 0) return 0
  return value
}

export function computeContextMetrics(input: ContextUsageInput): ContextUsageMetrics {
  const windowSize = safeNonNegative(input.contextWindow)
  const raw: Record<ContextCategoryKey, number> = {
    system: safeNonNegative(input.systemTokens),
    tools: safeNonNegative(input.toolsTokens),
    memory: safeNonNegative(input.memoryTokens),
    history: safeNonNegative(input.historyTokens),
    attachments: safeNonNegative(input.attachmentsTokens),
    other: safeNonNegative(input.otherTokens),
  }

  const usedTokens = Object.values(raw).reduce((sum, n) => sum + n, 0)
  const remainingTokens = Math.max(0, windowSize - usedTokens)
  const utilizationRatio = windowSize > 0 ? Math.min(1, usedTokens / windowSize) : 0
  const pressure: ContextUsageMetrics['pressure'] =
    utilizationRatio >= 0.9 ? 'critical' : utilizationRatio >= 0.75 ? 'warning' : 'normal'

  const segments: ContextCategorySegment[] = (Object.keys(raw) as ContextCategoryKey[])
    .map((key) => ({
      key,
      tokens: raw[key],
      ratio: windowSize > 0 ? raw[key] / windowSize : 0,
    }))
    .filter((segment) => segment.tokens > 0)

  return {
    contextWindow: windowSize,
    usedTokens,
    remainingTokens,
    utilizationRatio,
    pressure,
    segments,
  }
}

export interface UseContextLifecycleOptions<T> {
  teamId?: string
  botId: string
  sessionId: string
  open: boolean
  expanded?: boolean
  fetchLifecycle: (params: {
    botId: string
    sessionId: string
    limit: number
    signal?: AbortSignal
  }) => Promise<T>
}

export function useContextLifecycle<T>(options: UseContextLifecycleOptions<T>) {
  const limit = options.expanded
    ? CONTEXT_LIFECYCLE_EXPANDED_LIMIT
    : CONTEXT_LIFECYCLE_INITIAL_LIMIT
  const bid = options.botId.trim()
  const sid = options.sessionId.trim()

  return useQuery({
    queryKey: ['context-lifecycle', bid, sid, options.teamId, limit] as const,
    queryFn: ({ signal }) =>
      options.fetchLifecycle({ botId: bid, sessionId: sid, limit, signal }),
    enabled: options.open && Boolean(bid) && Boolean(sid),
    gcTime: CONTEXT_LIFECYCLE_GC_TIME_MS,
    placeholderData: (previousData, previousQuery) => {
      const prevKey = previousQuery?.queryKey
      if (prevKey?.[0] === 'context-lifecycle' && prevKey[1] === bid && prevKey[2] === sid && prevKey[3] === options.teamId) {
        return previousData
      }
      return undefined
    },
  })
}
