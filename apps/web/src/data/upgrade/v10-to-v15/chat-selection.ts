import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeSessionGet } from '@/infra/tab-storage'
import { workspaceSessionKey } from '../../account/workspace-session'
import { readDraftBot, rememberDraftBot } from '../../preferences/draft-bot'
import { WORKBENCH_KEY, activeChatTab, chatSession } from './workbench'
import { readRecord, readV10WorkspaceOwner, record } from './workspace'

function readLegacyBotId(): string | null {
  const raw = (safeSessionGet('chat-bot-id') ?? safeLocalGet('chat-bot-id'))?.trim()
  if (!raw) return null
  if (!raw.startsWith('"')) return raw
  try { const parsed: unknown = JSON.parse(raw); return typeof parsed === 'string' ? parsed.trim() || null : null } catch { return null }
}

let lastChat: { scope: string; userId: string; botId: string; sessionId: string } | undefined

export const readV10ActiveChat = (scope: string, botId: string) =>
  lastChat?.scope === scope && lastChat.botId === botId ? lastChat : undefined

export function stageV10DraftBot() {
  lastChat = undefined
  const botId = readLegacyBotId()
  const owner = botId && readV10WorkspaceOwner()
  if (!owner || !botId) return
  const scope = workspaceSessionKey(owner.userId, owner.teamId)
  if (!readDraftBot(scope)) rememberDraftBot(scope, botId)
  if (!safeSessionGet('chat-bot-id')) return
  const layout = readRecord(safeSessionGet(WORKBENCH_KEY))
  const tab = activeChatTab(layout, botId)
  const sessionId = tab && chatSession(layout, botId, tab)
  if (sessionId) lastChat = { scope, userId: owner.userId, botId, sessionId }
}

export function resolveLegacyDraftBotId(userId?: string): string | null {
  if (!getBrowserHost().getRuntimeConfig().requiresTeamScope) {
    const tab = readLegacyBotId()
    if (tab) return tab
  }
  const uid = userId?.trim()
  if (!uid) return null
  try {
    const parsed: unknown = JSON.parse(safeLocalGet('memoh:chat:last-bots') ?? '')
    const match = Array.isArray(parsed)
      ? parsed.map(record).find((entry) => typeof entry.userId === 'string' && entry.userId.trim() === uid)
      : undefined
    return typeof match?.botId === 'string' ? match.botId.trim() || null : null
  } catch { return null }
}
