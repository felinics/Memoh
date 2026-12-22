import { getBrowserHost } from '@/infra/browser-host'
import {
  clearLocalByPrefix, readTabScopedJson, safeLocalGet, safeLocalRemove, safeLocalSet, writeTabScopedJson,
} from '@/infra/tab-storage'

export type ComposerDraftMap = Record<string, string>
export const DRAFTS_STORAGE_KEY = 'chat-input-drafts'
// 1.0 still owns the localStorage entry named chat-input-drafts for rollback.
const BACKUP_PREFIX = 'memoh:v15:composer:'
// The last successfully backed-up value lets us clear our own copy even
// after a quota error, without removing another tab's newer edit.
const opened = new Map<string, string | null>()

function canBackUp(key: string) {
  const [, userId, teamId, botId, tabId] = key.split(':')
  return !key.startsWith('desktop:') && userId && userId !== 'local' && teamId && botId && tabId
    && (teamId !== 'default' || !getBrowserHost().getRuntimeConfig().requiresTeamScope)
}

function snapshot(map: ComposerDraftMap, key: string) {
  return JSON.stringify({ text: map[key], location: map['@location:' + key], retry: map['@queue:' + key] })
}

// A new tab takes one copy per conversation. Live tabs keep editing their own
// sessionStorage, even when a different tab clears or edits the same draft.
export function readDraftMap(key?: string, mode: 'open' | 'peek' = 'open'): ComposerDraftMap {
  const stored = readTabScopedJson<ComposerDraftMap>(DRAFTS_STORAGE_KEY, {})
  const map = stored && typeof stored === 'object' && !Array.isArray(stored) ? stored : {}
  if (!key || opened.has(key) || !canBackUp(key)) return map
  // A welcome-screen check must not freeze the slot before the user opens it.
  if (mode === 'open') opened.set(key, map[key] ? snapshot(map, key) : null)
  if (map[key]) return map
  const raw = safeLocalGet(BACKUP_PREFIX + key)
  if (!raw) return map
  try {
    const backup = JSON.parse(raw)
    if (typeof backup?.text !== 'string' || !backup.text) return map
    map[key] = backup.text
    if (typeof backup.location === 'string') map['@location:' + key] = backup.location
    if (typeof backup.retry === 'string') map['@queue:' + key] = backup.retry
    if (mode === 'open') {
      opened.set(key, raw)
      writeTabScopedJson(DRAFTS_STORAGE_KEY, map)
    }
  } catch {
    // Ignore a damaged backup without disturbing this tab's other drafts.
  }
  return map
}

export function writeDraftMap(map: ComposerDraftMap, key: string, from?: string) {
  writeTabScopedJson(DRAFTS_STORAGE_KEY, map)
  for (const slot of from && from !== key ? [key, from] : [key]) {
    if (!canBackUp(slot)) continue
    const id = BACKUP_PREFIX + slot
    if (map[slot]) {
      const value = snapshot(map, slot)
      safeLocalSet(id, value)
      if (safeLocalGet(id) === value) opened.set(slot, value)
    } else {
      const previous = opened.get(slot)
      if (previous && safeLocalGet(id) === previous) safeLocalRemove(id)
      opened.set(slot, null)
    }
  }
}

export function hasUnbackedDrafts() {
  if (!opened.size) return false
  // Quota failures and edits in another tab can both leave this tab with
  // the only copy. Check at page leave instead of listening to every edit.
  const map = readDraftMap()
  for (const key of opened.keys()) {
    if (map[key] && safeLocalGet(BACKUP_PREFIX + key) !== snapshot(map, key)) return true
  }
  return false
}

export function clearDraftBackups() {
  opened.clear()
  clearLocalByPrefix(BACKUP_PREFIX)
}
