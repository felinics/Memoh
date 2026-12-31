import { getBrowserHost } from '@/infra/browser-host'
import { safeLocalGet, safeLocalRemove, safeLocalSet, safeSessionGet } from '@/infra/tab-storage'
import { useCurrentUserQuery } from '../../account/auth.queries'
import { canUseBotList, useBotsQuery } from '../../bots/bots.queries'
import { registerSessionResetHook } from '../../sync/auth-session'
import { getCurrentTeamId, useCurrentTeamId } from '../../transport/client'
import { WORKBENCH_KEY, chatSession } from './workbench'
import { readRecord, readV10OwnerUserId, readV10WorkspaceOwner } from './workspace'

const RECOVERY_KEY = 'memoh:v15:upgrade:composer'

export interface PendingV10Draft { readonly botId: string; readonly sessionId: string | null; readonly text: string }
export interface UsePendingV10DraftOptions { readonly scope?: { readonly userId: string; readonly teamId: string } }
interface Recovery { readonly userId: string; readonly drafts: readonly PendingV10Draft[] }

// Keep object identity only while the shared recovery record is unchanged.
// Another tab may already have consumed the draft since the welcome screen.
let cachedRaw: string | null | undefined
let cached: Recovery | null = null

function readRecovery(): Recovery | null {
  const raw = safeLocalGet(RECOVERY_KEY)
  if (raw === cachedRaw) return cached
  cachedRaw = raw
  const saved = readRecord(raw)
  const userId = typeof saved.userId === 'string' ? saved.userId.trim() : ''
  cached = userId && Array.isArray(saved.drafts) ? { userId, drafts: saved.drafts as PendingV10Draft[] } : null
  return cached
}

function saveRecovery(next: Recovery | null) {
  cached = next
  if (!next) safeLocalRemove(RECOVERY_KEY)
  else safeLocalSet(RECOVERY_KEY, JSON.stringify(next))
  cachedRaw = safeLocalGet(RECOVERY_KEY)
}

registerSessionResetHook('v10-drafts', (reason) => {
  if (reason === 'logout' || reason === 'token-cleared') saveRecovery(null)
})

// Stage unsent 1.0 composer drafts once per user without deleting the 1.0 key (for rollback).
export function stageV10Drafts() {
  const userId = readV10WorkspaceOwner()?.userId ?? readV10OwnerUserId()
  if (!userId) return
  const existing = readRecovery()
  if (existing?.userId === userId) return
  if (existing) saveRecovery(null)

  const source = readRecord(safeLocalGet('chat-input-drafts'))
  const layout = readRecord(safeLocalGet(WORKBENCH_KEY))
  const tabLayout = readRecord(safeSessionGet(WORKBENCH_KEY))
  const drafts: PendingV10Draft[] = []
  for (const [key, text] of Object.entries(source)) {
    const sep = key.indexOf(':')
    if (sep <= 0 || typeof text !== 'string' || !text.trim()) continue
    const botId = key.slice(0, sep)
    if (!/^[\w-]+$/.test(botId)) continue
    const tabId = key.slice(sep + 1)
    // Null explicitly means a new chat. Never let a stale tab assign it
    // to a conversation, or guess between conflicting conversation IDs.
    const shared = chatSession(layout, botId, tabId)
    const current = chatSession(tabLayout, botId, tabId)
    const sessionId = shared !== undefined && current !== undefined && shared !== current
      ? null
      : shared ?? current ?? null
    if (sessionId !== null && !/^[\w-]+$/.test(sessionId)) continue
    drafts.push({ botId, sessionId, text })
  }
  if (drafts.length) saveRecovery({ userId, drafts })
}

export function usePendingV10Draft(
  botId: string,
  sessionId: string | null,
  options: UsePendingV10DraftOptions = {},
): PendingV10Draft | null {
  const { data: user } = useCurrentUserQuery({ enabled: false })
  const { teamId: activeTeamId } = useCurrentTeamId()
  const requiresTeamScope = getBrowserHost().getRuntimeConfig().requiresTeamScope
  const teamId = options.scope?.teamId ?? activeTeamId
  const botsQuery = useBotsQuery({ enabled: false, teamId })
  const recovery = readRecovery()
  const bid = botId.trim()
  if (!bid || !recovery || !user?.id || user.id !== recovery.userId) return null
  if (requiresTeamScope && (!teamId || teamId === 'default' || teamId !== activeTeamId)) return null
  if (options.scope && options.scope.userId !== user.id) return null
  if (!canUseBotList(botsQuery) || !botsQuery.data?.items?.some((item) => item.id?.trim() === bid)) return null

  return recovery.drafts.find((item) => item.botId === bid && item.sessionId === sessionId) ?? null
}

export function claimV10Draft(
  draft: PendingV10Draft,
  expectedTeamId: string | undefined,
  restore: () => boolean,
): void {
  const recovery = readRecovery()
  if (!recovery?.drafts.includes(draft)) return
  if (expectedTeamId !== undefined && getBrowserHost().getRuntimeConfig().requiresTeamScope && getCurrentTeamId() !== expectedTeamId) return
  // Validate the rendered entry before writing anything to the shared backup.
  if (!restore()) return
  saveRecovery({ userId: recovery.userId, drafts: recovery.drafts.filter((item) => item !== draft) })
}
