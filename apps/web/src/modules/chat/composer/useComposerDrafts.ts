import { useLayoutEffect, useSyncExternalStore } from 'react'
import type { RequestedSkillSelection } from '@memohai/core/chat-engine'
import {
  claimV10Draft,
  registerSessionResetHook,
  resolveCurrentPreferencesScope,
  usePendingV10Draft,
  type PreferencesScope,
} from '@/data'
import type { ChatDraft } from '@/data/chat/chatTurn'
import { getBrowserHost } from '@/infra/browser-host'
import { readTabScopedRaw, safeSessionGet, safeSessionRemove } from '@/infra/tab-storage'
import {
  DRAFTS_STORAGE_KEY, clearDraftBackups, hasUnbackedDrafts, readDraftMap, writeDraftMap, type ComposerDraftMap,
} from './composer-draft-storage'

interface QueueRetry {
  readonly kind: 'follow-up' | 'steer'
  readonly invocationId: string
}

export type { ComposerDraftMap } from './composer-draft-storage'

// The draft may survive a reload. Permission to send it belongs only to
// this tab's transition from onboarding and expires on the first edit.
let onboardingMessage: { key: string; text: string } | undefined

export function prepareOnboardingMessage(botId: string, text: string) {
  const key = composerDraftKey(botId, 'primary', null, undefined, true)
  if (hasContent(readContent(key))) return
  writeText(key, text)
  onboardingMessage = { key, text }
}

export function takeOnboardingMessage(key: string) {
  const message = onboardingMessage
  onboardingMessage = undefined
  if (message?.key === key) return message.text
}

export interface DraftLocation {
  readonly folderId?: string | null
  readonly targetId?: string | null
  readonly folderTargetId?: string
  readonly invalid?: boolean
}

// A side entry preserves the string-valued text slots read by earlier builds.
// Text and its location share one storage write. A real session is already
// bound by the server and must never inherit a draft's override.
function setLocation(map: ComposerDraftMap, key: string, location?: DraftLocation) {
  const field = '@location:' + key
  if (!map[key] || !key.endsWith(':draft')) delete map[field]
  else if (location) {
    if (location.invalid) map[field] = 'invalid'
    else if (location.folderId) map[field] = 'folder:' + location.folderId + ':' + (location.folderTargetId ?? '')
    else if (location.targetId) map[field] = 'computer:' + location.targetId
    else delete map[field]
  }
}

function locationValue(key: string, map: ComposerDraftMap) {
  const field = '@location:' + key
  if (!key.endsWith(':draft') || !readDraftText(key, map) || !(field in map)) return ''
  return typeof map[field] === 'string' && map[field] ? map[field] : 'invalid'
}

function parseLocation(value: string): DraftLocation | undefined {
  if (!value) return
  const fields = value.split(':')
  if (fields.length === 3 && fields[0] === 'folder' && fields[1] && fields[2]) {
    return { folderId: fields[1], folderTargetId: fields[2] }
  }
  if (fields.length === 2 && fields[0] === 'computer' && fields[1]) return { targetId: fields[1] }
  return { invalid: true }
}

export function useDraftLocation(key: string) {
  const parts = useDraftParts(key)
  const value = useSyncExternalStore(
    subscribeDrafts,
    () => key ? locationValue(key, readDraftMap(key)) : '',
    () => '',
  )
  return parseLocation(value) ?? parts.location
}

export function changeDraftLocation(key: string, location: DraftLocation) {
  if (!key.endsWith(':draft')) return
  const map = readDraftMap(key)
  const parts = getDraftParts(key)
  const inMemory = parts.files.length || parts.requestedSkills.length
  if (inMemory) storeParts(key, { ...parts, location })
  const before = map['@location:' + key]
  setLocation(map, key, location)
  const changed = before !== map['@location:' + key]
  if (changed) writeDraftMap(map, key)
  if (changed || inMemory) emitDraftChange()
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
  for (const { files, saved, requestedSkills } of extras.values()) {
    if (files.length || saved.length || requestedSkills.length) return true
  }
  const value = readTabScopedRaw(DRAFTS_STORAGE_KEY)
  return value !== null && value !== '{}' && value !== safeSessionGet(DRAFTS_STORAGE_KEY)
}

export interface DraftFile {
  readonly id: string
  readonly file: File
  readonly source: 'upload' | 'paste'
}

interface DraftParts {
  readonly files: readonly DraftFile[]
  readonly requestedSkills: readonly RequestedSkillSelection[]
}

interface ComposerDraft extends DraftParts {
  readonly text: string
  readonly location?: DraftLocation
  readonly queueRetry?: QueueRetry
}

interface DraftExtras extends DraftParts {
  readonly saved: readonly ComposerDraft[]
  // Files and skills can form a complete draft without text. Their target
  // lives only as long as those in-memory parts, never as an orphaned override.
  readonly location?: DraftLocation
}

// Files never go into Web Storage. Their lifetime is the tab's signed-in session.
const extras = new Map<string, DraftExtras>()
const workspaces = new Map<string, ReturnType<typeof createWorkspaceDrafts>>()
const empty: DraftExtras = { files: [], requestedSkills: [], saved: [] }
const listeners = new Set<() => void>()
let generation = 0

registerSessionResetHook('composer-drafts', (reason) => {
  // A rejected send can settle after a 401. Only an explicit sign-out discards it.
  if (reason !== 'logout' && reason !== 'token-cleared') return
  onboardingMessage = undefined
  generation++
  // Closing a queued send can restore a draft between the session's storage
  // cleanup and this hook. Invalidate late writers before clearing it here.
  safeSessionRemove(DRAFTS_STORAGE_KEY)
  clearDraftBackups()
  extras.clear()
  workspaces.clear()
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
function draftSlot(botId: string, tabId: string, scope: PreferencesScope) {
  const host = getBrowserHost()
  const owner = host.kind === 'desktop' ? `desktop:${encodeURIComponent(host.serverConnection?.storageScope ?? '')}:` : ''
  const prefix = owner + [scope.edition, scope.userId, scope.teamId, botId.trim(), tabId.trim()].join(':')
  return (id?: string | null, main = false) => prefix + ':' + (id?.trim() || (main ? 'main' : 'draft'))
}

export function composerDraftKey(
  botId: string,
  tabId: string,
  sessionId?: string | null,
  scope = resolveCurrentPreferencesScope(),
  main = false,
): string {
  return draftSlot(botId, tabId, scope)(sessionId, main)
}

// The draft ID owns pending files and is promoted to the conversation ID at
// first submit. Keep it and the original inputs alive for the same signed-in
// tab as the files, not just the lifetime of a wide or compact shell.
export function workspaceDrafts(userId: string, teamId: string, newChatId: () => string) {
  const scope = resolveCurrentPreferencesScope({ userId, teamId })
  const slot = draftSlot('default', 'primary', scope)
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

function readDraftText(key: string, map = readDraftMap(key)): string {
  // Ignore malformed values without deleting unknown slots on the next save.
  return typeof map[key] === 'string' ? map[key] : ''
}

// A restored queue message can outlive the component that first sent it.
// Keep its request ID with this exact draft and drop it on the next edit.
function readQueueRetry(key: string, map: ComposerDraftMap): QueueRetry | undefined {
  const encoded = map['@queue:' + key]
  if (typeof encoded !== 'string' || !readDraftText(key, map)) return
  const [kind, invocationId, extra] = encoded.split(':')
  if ((kind === 'follow-up' || kind === 'steer') && invocationId && extra === undefined) {
    return { kind, invocationId }
  }
}

function writeText(key: string, value: string, from?: string, location?: DraftLocation, retry?: QueueRetry): ComposerDraftMap {
  if (onboardingMessage?.key === key || (from && onboardingMessage?.key === from)) onboardingMessage = undefined
  const map = readDraftMap(key)
  if (from) {
    delete map[from]
    delete map['@queue:' + from]
    setLocation(map, from)
  }
  if (value) map[key] = value
  else delete map[key]
  if (value && retry) map['@queue:' + key] = retry.kind + ':' + retry.invocationId
  else delete map['@queue:' + key]
  setLocation(map, key, location)
  writeDraftMap(map, key, from)
  emitDraftChange()
  return map
}

export function writeComposerDraft(
  botId: string,
  tabId: string,
  value: string,
  options: { onlyIfEmpty?: boolean; sessionId?: string | null } = {},
): 'saved' | 'occupied' | 'failed' {
  if (!botId.trim() || !tabId.trim()) return 'failed'
  const key = composerDraftKey(botId, tabId, options.sessionId)
  if (options.onlyIfEmpty && hasContent(readContent(key))) return 'occupied'
  const map = writeText(key, value)
  // Report a failed durable prefill even when an in-memory copy is visible.
  if (options.onlyIfEmpty && safeSessionGet(DRAFTS_STORAGE_KEY) !== JSON.stringify(map)) return 'failed'
  return 'saved'
}

function hasContent(draft: ComposerDraft): boolean {
  return Boolean(draft.text || draft.files.length || draft.requestedSkills.length)
}

function readContent(key: string, map = readDraftMap(key)): ComposerDraft {
  const { files, requestedSkills, location } = getDraftParts(key)
  return {
    text: readDraftText(key, map), files, requestedSkills,
    location: parseLocation(locationValue(key, map)) ?? location, queueRetry: readQueueRetry(key, map),
  }
}

function storeParts(key: string, next: DraftExtras) {
  if (next.files.length || next.requestedSkills.length) extras.set(key, next)
  else if (next.saved.length) extras.set(key, { ...empty, saved: next.saved })
  else extras.delete(key)
}

export function updateDraft(key: string, { text, ...patch }: Partial<ComposerDraft & DraftExtras>): void {
  storeParts(key, { ...getDraftParts(key), ...patch })
  if (text === undefined) emitDraftChange()
  else writeText(key, text)
}

function replaceContent(key: string, content: ComposerDraft, saved: readonly ComposerDraft[], from?: string) {
  const { text, files, requestedSkills } = content
  storeParts(key, { files, requestedSkills, saved, location: content.location })
  if (from) extras.delete(from)
  writeText(key, text, from, content.location ?? {}, content.queueRetry)
}

// A late failure or session confirmation must not overwrite newer input.
function restoreContent(key: string, draft: ComposerDraft, from?: string) {
  const current = readContent(key)
  const saved = [...(from ? getDraftParts(from).saved : []), ...getDraftParts(key).saved]
  if (hasContent(current) && hasContent(draft)) saved.unshift(draft)
  replaceContent(key, hasContent(current) ? current : draft, saved, from)
}

function moveDraft(from: string, key: string) {
  if (from === key) return
  const draft = readContent(from)
  if (hasContent(draft) || getDraftParts(from).saved.length) restoreContent(key, draft, from)
}

// Changing the recipient in the welcome composer moves the user's input.
// Skills and workspace selections are only valid for their original Bot.
export function moveWelcomeDraft(from: string, to: string) {
  if (from === to || !from.endsWith(':draft') || !to.endsWith(':draft')) return
  const { text, files } = readContent(from)
  if (!text && !files.length) return

  const previous = readContent(to)
  const saved = getDraftParts(to).saved
  storeParts(from, { ...getDraftParts(from), files: [] })
  storeParts(to, {
    files, requestedSkills: [],
    saved: hasContent(previous) ? [previous, ...saved] : saved,
  })
  writeText(to, text, from, {})
}

export function captureDraftRecovery(
  botId: string,
  tabId: string,
  sessionId: string | null,
  content: ComposerDraft,
  scope = resolveCurrentPreferencesScope(),
  main = false,
) {
  const owner = generation
  const slot = draftSlot(botId, tabId, scope)
  let key = slot(sessionId, main)
  let queueRetry = content.queueRetry

  return {
    setQueueRetry(retry?: QueueRetry) {
      queueRetry = retry
    },
    restore() {
      if (generation === owner) restoreContent(key, { ...content, queueRetry })
    },
    moveTo(id: string) {
      if (generation !== owner) return
      const from = key
      key = slot(id)
      moveDraft(from, key)
    },
  }
}

export function getDraftParts(key: string) {
  return extras.get(key) ?? empty
}

export function useDraftParts(key: string) {
  return useSyncExternalStore(subscribeDrafts, () => getDraftParts(key), () => empty)
}

export function useHasComposerDraft(
  botId: string,
  tabId: string,
  sessionId?: string | null,
  scope?: PreferencesScope,
  main = false,
): boolean {
  const hasScope = Boolean(botId.trim() && tabId.trim())
  const key = composerDraftKey(botId, tabId, sessionId, scope, main)
  return useSyncExternalStore(
    subscribeDrafts,
    () => hasScope && hasContent(readContent(key, readDraftMap(key, 'peek'))),
    () => false,
  )
}

export function useComposerDrafts(
  botId: string,
  tabId: string,
  sessionId?: string | null,
  scope?: PreferencesScope,
  location?: DraftLocation,
  main = false,
) {
  const hasScope = Boolean(botId.trim() && tabId.trim())
  const key = composerDraftKey(botId, tabId, sessionId, scope, main)
  // Another device can create the main session while this tab is still drafting.
  const pendingMain = hasScope && main && sessionId ? composerDraftKey(botId, tabId, null, scope, true) : null
  useLayoutEffect(() => {
    if (pendingMain) moveDraft(pendingMain, key)
  }, [pendingMain, key])
  const pendingV10 = usePendingV10Draft(
    // The main session may still be loading. Only a new chat owns an unbound draft.
    hasScope && (!main || sessionId?.trim()) ? botId : '',
    sessionId?.trim() || null,
    { scope },
  )
  useLayoutEffect(() => {
    if (!hasScope || !pendingV10) return
    claimV10Draft(pendingV10, scope?.teamId, () => {
      // Existing 1.5 content supersedes the old draft, even after a later clear.
      if (hasContent(readContent(key))) return true
      writeText(key, pendingV10.text)
      return readDraftText(key) === pendingV10.text
    })
  }, [hasScope, key, pendingV10, scope?.teamId])
  const { saved, requestedSkills } = useDraftParts(key)
  const draft = useSyncExternalStore(
    subscribeDrafts,
    () => (hasScope ? readDraftText(key) : ''),
    () => '',
  )

  function setDraft(value: string): void {
    if (hasScope) writeText(key, value, undefined, location)
  }

  function switchDraft() {
    const [next, ...remaining] = saved
    if (!next) return
    const current = readContent(key)
    if (hasContent(current)) remaining.push(current)
    replaceContent(key, next, remaining)
  }

  return {
    draftKey: key,
    queueRetryForSubmit() {
      const map = readDraftMap(key)
      return readDraftText(key, map) === draft ? readQueueRetry(key, map) : undefined
    },
    draft,
    setDraft,
    clearDraft: () => setDraft(''),
    requestedSkills,
    setRequestedSkills: (skills: readonly RequestedSkillSelection[]) => updateDraft(key, { requestedSkills: skills, location }),
    savedDraft: saved[0],
    switchDraft,
    discardSavedDraft: () => updateDraft(key, { saved: saved.slice(1) }),
  }
}
