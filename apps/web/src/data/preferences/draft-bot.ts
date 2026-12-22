import { readTabScopedRaw, writeTabScopedRaw } from '@/infra/tab-storage'
import { PREFERENCES_V15_STORAGE_PREFIX } from '../sync/auth-session'

function key(scope: string) {
  return `${PREFERENCES_V15_STORAGE_PREFIX}draft-bot:v1:${scope}`
}

// An explicit selection belongs to this tab. Other tabs only use the local
// copy when first entering the same account and workspace.
export function readDraftBot(scope: string): string | null {
  return scope ? readTabScopedRaw(key(scope), { seed: true })?.trim() || null : null
}

export function rememberDraftBot(scope: string, botId: string) {
  if (scope && botId.trim()) writeTabScopedRaw(key(scope), botId.trim(), { seed: true })
}
