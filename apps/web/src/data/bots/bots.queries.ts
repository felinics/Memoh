import {
  type GetBotsByBotIdCompactionLogsData,
  type GetBotsByBotIdTokenUsageData,
  type GetBotsByBotIdTokenUsageRecordsData,
  type GetBotsResponse,
} from '@memohai/sdk'
import { QUERY_KEY_HEADS } from '../sync/query-keys'

export type BotsListResult = GetBotsResponse

export const botKeys = {
  all: [QUERY_KEY_HEADS.bots] as const,
  list: (teamId: string) => [...botKeys.all, 'list', teamId] as const,
  detail: (teamId: string, botId: string) => [...botKeys.all, 'detail', teamId, botId] as const,
  nameAvailability: (teamId: string, name: string, excludeBotId = '') =>
    [...botKeys.all, 'name-availability', teamId, name, excludeBotId] as const,
  checks: (teamId: string, botId: string) => [...botKeys.all, 'checks', teamId, botId] as const,
  settings: (teamId: string, botId: string) =>
    [...botKeys.all, 'settings', teamId, botId] as const,
  tokenUsage: (teamId: string, botId: string, query?: GetBotsByBotIdTokenUsageData['query']) =>
    [...botKeys.all, 'token-usage', teamId, botId, query ?? null] as const,
  tokenUsageRecords: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdTokenUsageRecordsData['query'],
  ) => [...botKeys.all, 'token-usage-records', teamId, botId, query ?? null] as const,
  compactionLogs: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdCompactionLogsData['query'],
  ) => [...botKeys.all, 'compaction-logs', teamId, botId, query ?? null] as const,
  backupSummary: (teamId: string, botId: string) =>
    [...botKeys.all, 'backup-summary', teamId, botId] as const,
}
