import { readTabScopedJson, safeSessionRemove, writeTabScopedJson } from '@/infra/tab-storage'
import { workspaceExtensions } from '../edition-extensions'
import { registerSessionResetHook } from '../sync/auth-session'

const STORAGE_KEY = 'memoh:v15:bot-creation'
export type BotCreationFlow = 'dialog' | 'onboarding'

export interface InitialGrant {
  subject_type: 'everyone' | 'user'
  user_id?: string
  permissions: string[]
}

// Once the server returns a botId, drop the creation request body so
// subsequent retries resume workspace/settings instead of creating a duplicate Bot.
export type PendingBotCreation =
  | {
      requestKey: string
      displayName: string
      avatar: unknown
      avatarUrl?: string
      modelId?: string
      aclPreset?: string
      grants?: InitialGrant[]
    }
  | { botId: string; modelId?: string; grants?: InitialGrant[] }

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
  const grants = Array.isArray(saved.grants) ? saved.grants.filter(grant =>
    (grant?.subject_type === 'everyone' || (grant?.subject_type === 'user' && typeof grant.user_id === 'string'))
    && Array.isArray(grant.permissions) && grant.permissions.every(p => typeof p === 'string'),
  ) : undefined
  if ('botId' in saved) {
    return typeof saved.botId === 'string' && saved.botId.trim()
      ? { botId: saved.botId.trim(), modelId, grants }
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
    aclPreset: typeof saved.aclPreset === 'string' ? saved.aclPreset : undefined,
    grants,
    modelId,
    ...workspaceExtensions().restoreCreateOptions?.(saved),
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
