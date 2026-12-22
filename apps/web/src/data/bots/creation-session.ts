import { readTabScopedJson, safeSessionRemove, writeTabScopedJson } from '@/infra/tab-storage'
import { registerSessionResetHook } from '../sync/auth-session'

const STORAGE_KEY = 'memoh:v15:bot-creation'
export type BotCreationFlow = 'dialog' | 'onboarding'

// Once the server returns a botId, drop the creation request body so
// subsequent retries resume workspace/settings instead of creating a duplicate Bot.
export type PendingBotCreation =
  | {
      requestKey: string
      displayName: string
      avatar: unknown
      avatarUrl?: string
      modelId?: string
      workspaceClassCode?: string
      volumeCapacityBytes?: number
    }
  | { botId: string; modelId?: string }

let entries: Record<string, Partial<Record<BotCreationFlow, PendingBotCreation>>> | undefined

function sessions() {
  if (!entries) {
    const raw = readTabScopedJson<typeof entries>(STORAGE_KEY, undefined)
    entries = raw && typeof raw === 'object' && !Array.isArray(raw) ? raw : {}
  }
  return entries
}

export function readBotCreation(scope: string, flow: BotCreationFlow): PendingBotCreation | null {
  if (!scope) return null
  const saved = sessions()[scope]?.[flow]
  if (!saved || typeof saved !== 'object') return null
  const modelId = typeof saved.modelId === 'string' ? saved.modelId : undefined
  if ('botId' in saved) {
    return typeof saved.botId === 'string' && saved.botId.trim()
      ? { botId: saved.botId.trim(), modelId }
      : null
  }
  if (typeof saved.requestKey !== 'string' || !saved.requestKey
    || typeof saved.displayName !== 'string' || !saved.displayName.trim()) {
    return null
  }
  return {
    requestKey: saved.requestKey,
    displayName: saved.displayName,
    avatar: saved.avatar,
    avatarUrl: saved.avatarUrl,
    modelId,
    workspaceClassCode: typeof saved.workspaceClassCode === 'string' ? saved.workspaceClassCode.trim() || undefined : undefined,
    volumeCapacityBytes: typeof saved.volumeCapacityBytes === 'number' && saved.volumeCapacityBytes > 0
      ? saved.volumeCapacityBytes
      : undefined,
  }
}

export function saveBotCreation(
  scope: string,
  flow: BotCreationFlow,
  pending: PendingBotCreation | null,
): void {
  if (!scope) return
  const all = sessions()
  const current = { ...all[scope] }
  if (pending) current[flow] = pending
  else delete current[flow]
  if (Object.keys(current).length) all[scope] = current
  else delete all[scope]
  if (Object.keys(all).length) writeTabScopedJson(STORAGE_KEY, all)
  else safeSessionRemove(STORAGE_KEY)
}

registerSessionResetHook('bot-creation', (reason) => {
  if (reason === 'logout' || reason === 'token-cleared') {
    entries = {}
    safeSessionRemove(STORAGE_KEY)
  }
})
