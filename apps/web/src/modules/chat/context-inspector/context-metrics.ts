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
