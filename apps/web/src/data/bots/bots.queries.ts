import type { BotsBot } from './bot-summary'
import { QUERY_KEY_HEADS } from '../sync/query-keys'

export interface BotsListResult {
  readonly items: BotsBot[]
}

export const botKeys = {
  all: [QUERY_KEY_HEADS.bots] as const,
  list: (teamId: string) => [...botKeys.all, 'list', teamId] as const,
  detail: (teamId: string, botId: string) => [...botKeys.all, 'detail', teamId, botId] as const,
  nameAvailability: (teamId: string, name: string, excludeBotId = '') =>
    [...botKeys.all, 'name-availability', teamId, name, excludeBotId] as const,
  checks: (teamId: string, botId: string) => [...botKeys.all, 'checks', teamId, botId] as const,
  settings: (teamId: string, botId: string) =>
    [...botKeys.all, 'settings', teamId, botId] as const,
  backupSummary: (teamId: string, botId: string) =>
    [...botKeys.all, 'backup-summary', teamId, botId] as const,
}
