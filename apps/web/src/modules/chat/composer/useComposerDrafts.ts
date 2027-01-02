import { useSyncExternalStore } from 'react'
import {
  registerSessionResetHook,
  registerTeamSwitchHook,
  resolveCurrentPreferencesScope,
  type PreferencesScope,
} from '@/data'
import { newChatId, type ChatDraft, type WorkspaceBinding } from '@/data/chat/chatTurn'
import type { ChatSession } from '@/data/chat/chatHistory'
import type { Workspace } from '@/data/chat/workspaces.queries'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, safeSessionGet, safeSessionRemove } from '@/infra/tab-storage'
import {
  DRAFTS_STORAGE_KEY, clearDraftBackups, hasUnbackedDrafts, readDraftMap, writeDraftMap,
} from './composer-draft-storage'

export interface DraftFile {
  readonly id: string
  readonly file: File
}

interface DraftParts {
  readonly files: readonly DraftFile[]
}

export interface DraftWorkspace {
  readonly binding: WorkspaceBinding
  readonly workspace?: Workspace
  readonly invalid?: boolean
}

interface DraftExtras extends DraftParts {
  // A workspace can be selected before typing. Never put a machine or path in Web Storage.
  readonly workspace?: DraftWorkspace
  readonly saved: readonly { text: string; files: readonly DraftFile[]; workspace?: DraftWorkspace }[]
}

// Files never go into Web Storage. Their lifetime is the tab's signed-in session.
const extras = new Map<string, DraftExtras>()
const workspaces = new Map<string, ReturnType<typeof createWorkspaceDrafts>>()
const empty: DraftExtras = { files: [], saved: [] }
const listeners = new Set<() => void>()

registerSessionResetHook('composer-drafts', (reason) => {
  // A rejected send can settle after a 401. Only an explicit sign-out discards it.
  if (reason !== 'logout' && reason !== 'token-cleared') return
  safeSessionRemove(DRAFTS_STORAGE_KEY)
  clearDraftBackups()
  extras.clear()
  workspaces.clear()
  emitDraftChange()
})

registerTeamSwitchHook('composer-workspaces', () => {
  for (const [key, parts] of extras) {
    if (!parts.workspace && !parts.saved.some(draft => draft.workspace)) continue
    const saved = parts.saved.filter(draft => draft.text || draft.files.length).map(draft => draft.workspace ? { ...draft, workspace: undefined } : draft)
    storeParts(key, { ...parts, saved, workspace: undefined })
  }
  emitDraftChange()
})

function emitDraftChange(): void {
  for (const listener of listeners) {
    listener()
  }
}

function subscribeDrafts(listener: () => void): () => void {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}

// Capture the deployment with the sender. A late confirmation must not
// move old input into the server currently selected in the settings.
// The fixed `default:primary` segments keep drafts saved before this release readable.
function draftSlot(scope: PreferencesScope) {
  const host = getBrowserHost()
  const owner = host.kind === 'desktop' ? `desktop:${encodeURIComponent(host.serverConnection?.storageScope ?? '')}:` : ''
  const prefix = owner + [scope.edition, scope.userId, scope.teamId, 'default', 'primary'].join(':')
  return (id?: string | null) => prefix + ':' + (id?.trim() || 'draft')
}

// The draft ID owns pending files and is promoted to the conversation ID at
// first submit. Keep it and the original inputs alive for the same signed-in
// tab as the files, not just the lifetime of a wide or compact shell.
export function workspaceDrafts(userId: string, teamId: string, newChatId: () => string) {
  const scope = resolveCurrentPreferencesScope({ userId, teamId })
  const slot = draftSlot(scope)
  const key = slot()
  let drafts = workspaces.get(key)
  if (!drafts) {
    drafts = createWorkspaceDrafts(slot, newChatId)
    workspaces.set(key, drafts)
  }
  return drafts
}

function createWorkspaceDrafts(slot: ReturnType<typeof draftSlot>, newChatId: () => string) {
  const cache = new Map<string, ChatDraft>()
  let welcomeId = newChatId()
  const key = (id: string) => slot(id === welcomeId ? null : id)
  function get(id: string) {
    if (!cache.has(id)) {
      const draft = readDraftText(key(id))
      if (draft) cache.set(id, { draft, unconfirmed: [] })
    }
    return cache.get(id)
  }
  return {
    get welcomeId() { return welcomeId },
    adopt(id: string) {
      if (id === welcomeId) welcomeId = newChatId()
    },
    get,
    has: (id: string) => !!get(id),
    hasUnconfirmed() {
      for (const draft of cache.values()) if (draft.unconfirmed.length) return true
      return false
    },
    set(id: string, value: ChatDraft) {
      updateDraft(key(id), { text: value.draft })
      return cache.set(id, value)
    },
    delete(id: string) {
      updateDraft(key(id), { text: '' })
      return cache.delete(id)
    },
  }
}

// A reload keeps this window's text. Quitting the app also discards it.
export function hasDesktopDraftText(): boolean {
  const map = readDraftMap()
  return Object.keys(map).some(key => key.startsWith('desktop:') && readDraftText(key, map))
}

export function hasUnsavedDrafts(): boolean {
  if (hasUnbackedDrafts()) return true
  for (const drafts of workspaces.values()) {
    if (drafts.hasUnconfirmed()) return true
  }
  for (const { files, saved, workspace } of extras.values()) {
    if (files.length || saved.length || workspace) return true
  }
  const value = readTabScopedRaw(DRAFTS_STORAGE_KEY)
  return value !== null && value !== '{}' && value !== safeSessionGet(DRAFTS_STORAGE_KEY)
}

// Only offer recovery into an empty welcome slot. Recheck on click because a
// selection made after rendering can occupy the slot without text or files.
export function missingDraftRecovery(
  drafts: Pick<Map<string, ChatDraft>, 'has' | 'set' | 'delete' | 'get'>,
  session: ChatSession, draftId: string, text: string, failed?: ChatDraft['unconfirmed'][number],
) {
  const key = (id: string) => JSON.stringify([session.tenantId, session.userId, id])
  const from = key(session.conversationId)
  const to = key(draftId)
  function occupied() {
    const parts = getDraftParts(to)
    return drafts.has(draftId) || !!parts.files.length || !!parts.workspace
  }
  const edited = getDraftParts(from)
  const hasEdit = !!text || !!edited.files.length
  if ((!failed && !hasEdit) || occupied()) return
  return () => {
    if (occupied() || getDraftParts(from) !== edited) return
    const source = drafts.get(session.conversationId)
    if ((source?.draft ?? '') !== text || (failed && !source?.unconfirmed.includes(failed))) return
    // The failed input and any later edit are separate messages.
    const saved = [...edited.saved, ...getDraftParts(to).saved]
    if (failed && hasEdit) saved.unshift({ text, files: edited.files })
    const files = failed ? (failed.files ?? []).map(file => ({ file, id: newChatId() })) : edited.files
    const workspace = failed?.workspace ? { binding: failed.workspace } : undefined
    drafts.set(draftId, { draft: failed?.draft ?? text, unconfirmed: [] })
    updateDraft(to, { files, saved, workspace })
    drafts.delete(session.conversationId)
    updateDraft(from, { files: [], saved: [], workspace: undefined })
  }
}

function readDraftText(key: string, map = readDraftMap(key)): string {
  // Ignore malformed values without deleting unknown slots on the next save.
  return typeof map[key] === 'string' ? map[key] : ''
}

function writeText(key: string, value: string): void {
  const map = readDraftMap(key)
  if (value) map[key] = value
  else delete map[key]
  writeDraftMap(map, key)
  emitDraftChange()
}

function storeParts(key: string, next: DraftExtras) {
  if (next.files.length || next.workspace) extras.set(key, next)
  else if (next.saved.length) extras.set(key, { ...empty, saved: next.saved })
  else extras.delete(key)
}

export function updateDraft(key: string, { text, ...patch }: Partial<DraftExtras & { text: string }>): void {
  storeParts(key, { ...getDraftParts(key), ...patch })
  if (text === undefined) emitDraftChange()
  else writeText(key, text)
}

export function getDraftParts(key: string) {
  return extras.get(key) ?? empty
}

export function useDraftParts(key: string) {
  return useSyncExternalStore(subscribeDrafts, () => getDraftParts(key), () => empty)
}
