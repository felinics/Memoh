import { useQuery } from '@tanstack/react-query'
import {
  getBotsByBotIdTokenUsage,
  type HandlersDailyTokenUsage,
  type HandlersModelTokenUsage,
  type HandlersTokenUsageResponse,
} from '@memohai/sdk'
import { botKeys } from './bots.queries'
import { dataPlaneTeamHeaders, hasWorkspaceScope, sdkClient, useCurrentTeamId } from '../transport/client'

export type BotTokenUsageSessionType = 'chat' | 'discuss' | 'acp_agent' | 'schedule' | 'memory'

export interface BotTokenUsageParams {
  botId: string
  from: string
  to: string
  modelId?: string
  sessionType?: BotTokenUsageSessionType | string
  enabled?: boolean
  teamId?: string
}

export interface BotTokenUsageSummary {
  totalInputTokens: number
  totalOutputTokens: number
  totalCacheReadTokens: number
  totalReasoningTokens: number
  totalTokens: number
  byModel: HandlersModelTokenUsage[]
  raw: HandlersTokenUsageResponse
}

export interface BotTokenUsageDaily {
  chat: HandlersDailyTokenUsage[]
  discuss: HandlersDailyTokenUsage[]
  acp_agent: HandlersDailyTokenUsage[]
  schedule: HandlersDailyTokenUsage[]
  memory: HandlersDailyTokenUsage[]
  byModel: HandlersModelTokenUsage[]
  raw: HandlersTokenUsageResponse
}

export interface BotTokenUsageRecordsParams extends BotTokenUsageParams {
  limit?: number
  offset?: number
}

async function fetchBotTokenUsage(
  params: {
    botId: string
    from: string
    to: string
    modelId?: string
    sessionType?: string
    teamId: string
  },
  signal?: AbortSignal,
): Promise<HandlersTokenUsageResponse> {
  const { data } = await getBotsByBotIdTokenUsage({
    client: sdkClient,
    path: { bot_id: params.botId },
    query: {
      from: params.from,
      to: params.to,
      model_id: params.modelId || undefined,
      session_type: params.sessionType || undefined,
    },
    headers: dataPlaneTeamHeaders(params.teamId),
    signal,
    throwOnError: true,
  })
  return data
}

function summarizeTokenUsage(raw: HandlersTokenUsageResponse): BotTokenUsageSummary {
  const buckets: HandlersDailyTokenUsage[][] = [
    raw.chat ?? [],
    raw.discuss ?? [],
    raw.acp_agent ?? [],
    raw.schedule ?? [],
    raw.memory ?? [],
  ]
  let totalInputTokens = 0
  let totalOutputTokens = 0
  let totalCacheReadTokens = 0
  let totalReasoningTokens = 0

  for (const series of buckets) {
    for (const day of series) {
      totalInputTokens += day.input_tokens ?? 0
      totalOutputTokens += day.output_tokens ?? 0
      totalCacheReadTokens += day.cache_read_tokens ?? 0
      totalReasoningTokens += day.reasoning_tokens ?? 0
    }
  }

  return {
    totalInputTokens,
    totalOutputTokens,
    totalCacheReadTokens,
    totalReasoningTokens,
    totalTokens: totalInputTokens + totalOutputTokens,
    byModel: raw.by_model ?? [],
    raw,
  }
}

export function useBotTokenUsageSummaryQuery(params: BotTokenUsageParams) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = params.teamId ?? activeTeamId
  const botId = params.botId.trim()
  const modelId = params.modelId?.trim() || undefined
  const sessionType = params.sessionType?.trim() || undefined
  const query = {
    from: params.from,
    to: params.to,
    ...(modelId ? { model_id: modelId } : {}),
    ...(sessionType ? { session_type: sessionType } : {}),
  }

  return useQuery({
    queryKey: botKeys.tokenUsage(teamId, botId, query),
    queryFn: ({ signal }) =>
      fetchBotTokenUsage(
        {
          botId,
          from: params.from,
          to: params.to,
          modelId,
          sessionType,
          teamId,
        },
        signal,
      ),
    select: summarizeTokenUsage,
    enabled:
      (params.enabled ?? true)
      && Boolean(botId)
      && Boolean(params.from)
      && Boolean(params.to)
      && hasWorkspaceScope(teamId),
  })
}

export function useBotTokenUsageDailyQuery(params: BotTokenUsageParams) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = params.teamId ?? activeTeamId
  const botId = params.botId.trim()
  const modelId = params.modelId?.trim() || undefined
  const sessionType = params.sessionType?.trim() || undefined
  const query = {
    from: params.from,
    to: params.to,
    ...(modelId ? { model_id: modelId } : {}),
    ...(sessionType ? { session_type: sessionType } : {}),
  }

  return useQuery({
    queryKey: botKeys.tokenUsage(teamId, botId, query),
    queryFn: ({ signal }) =>
      fetchBotTokenUsage(
        {
          botId,
          from: params.from,
          to: params.to,
          modelId,
          sessionType,
          teamId,
        },
        signal,
      ),
    select: (raw): BotTokenUsageDaily => ({
      chat: raw.chat ?? [],
      discuss: raw.discuss ?? [],
      acp_agent: raw.acp_agent ?? [],
      schedule: raw.schedule ?? [],
      memory: raw.memory ?? [],
      byModel: raw.by_model ?? [],
      raw,
    }),
    enabled:
      (params.enabled ?? true)
      && Boolean(botId)
      && Boolean(params.from)
      && Boolean(params.to)
      && hasWorkspaceScope(teamId),
  })
}
