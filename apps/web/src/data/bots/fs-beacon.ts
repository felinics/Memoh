import type { ToolCallBlock } from '@memohai/core/chat-engine'

export const FS_BEACON_THROTTLE_MS = 150
const MAX_SEEN_TOOL_CALL_IDS = 1000

/**
 * Broadcast payload for a bot's filesystem changes:
 * - `string[]` when specific file paths are known
 * - `null` wildcard when a shell/exec command may have modified arbitrary paths
 */
export type FsBeaconListener = (paths: string[] | null) => void

const FS_TOOL_NAMES = new Set([
  'write',
  'write_file',
  'create_file',
  'edit',
  'edit_file',
  'apply_patch',
  'patch',
  'exec',
  'bash',
  'shell',
  'run_command',
])

function extractPathsFromTool(block: ToolCallBlock): string[] | null {
  const name = (typeof block.toolName === 'string' ? block.toolName : '').trim().toLowerCase()
  if (name === 'exec' || name === 'bash' || name === 'shell' || name === 'run_command') {
    return null
  }
  const paths = new Set<string>()
  const input = block.input && typeof block.input === 'object' ? (block.input as Record<string, unknown>) : null
  if (typeof input?.path === 'string' && input.path.trim()) paths.add(input.path.trim())
  if (typeof input?.file_path === 'string' && input.file_path.trim()) paths.add(input.file_path.trim())

  const result = block.result && typeof block.result === 'object'
    ? (block.result as Record<string, unknown>)
    : null
  for (const key of ['added', 'modified', 'deleted'] as const) {
    const arr = result?.[key]
    if (Array.isArray(arr)) {
      for (const item of arr) {
        if (typeof item === 'string' && item.trim()) paths.add(item.trim())
      }
    }
  }

  return paths.size > 0 ? [...paths] : null
}

interface PendingBotFlush {
  wildcard: boolean
  paths: Set<string>
  timer: ReturnType<typeof setTimeout> | null
}

export interface FsBeaconBus {
  subscribe: (botId: string, listener: FsBeaconListener) => () => void
  observeCompletedToolCall: (botId: string, block: ToolCallBlock) => boolean
  reset: () => void
}

export function createFsBeaconBus(throttleMs = FS_BEACON_THROTTLE_MS): FsBeaconBus {
  const listenersByBot = new Map<string, Set<FsBeaconListener>>()
  const pendingByBot = new Map<string, PendingBotFlush>()
  const seenFsToolCallIds = new Set<string>()

  function flushBot(botId: string) {
    const pending = pendingByBot.get(botId)
    if (!pending) return
    pendingByBot.delete(botId)
    const payload = pending.wildcard ? null : [...pending.paths]
    const listeners = listenersByBot.get(botId)
    if (!listeners) return
    for (const listener of [...listeners]) {
      listener(payload)
    }
  }

  function subscribe(botId: string, listener: FsBeaconListener): () => void {
    const bid = botId.trim()
    if (!bid) return () => {}
    let set = listenersByBot.get(bid)
    if (!set) {
      set = new Set()
      listenersByBot.set(bid, set)
    }
    set.add(listener)
    return () => {
      const current = listenersByBot.get(bid)
      if (!current) return
      current.delete(listener)
      if (current.size === 0) listenersByBot.delete(bid)
    }
  }

  function observeCompletedToolCall(botId: string, block: ToolCallBlock): boolean {
    const bid = botId.trim()
    if (!bid || !block.done) return false
    const name = (typeof block.toolName === 'string' ? block.toolName : '').trim().toLowerCase()
    if (!FS_TOOL_NAMES.has(name)) return false

    const callId = (typeof block.toolCallId === 'string' ? block.toolCallId : '').trim()
    if (callId) {
      const dedupeKey = `${bid}\u0000${callId}`
      if (seenFsToolCallIds.has(dedupeKey)) return false
      if (seenFsToolCallIds.size >= MAX_SEEN_TOOL_CALL_IDS) {
        const oldest = seenFsToolCallIds.values().next().value
        if (oldest !== undefined) seenFsToolCallIds.delete(oldest)
      }
      seenFsToolCallIds.add(dedupeKey)
    }

    const extracted = extractPathsFromTool(block)
    let pending = pendingByBot.get(bid)
    if (!pending) {
      pending = { wildcard: false, paths: new Set(), timer: null }
      pendingByBot.set(bid, pending)
    }
    if (extracted === null) {
      pending.wildcard = true
    } else {
      for (const path of extracted) pending.paths.add(path)
    }

    // Trailing 150ms throttle: reset timer on each new event.
    if (pending.timer) clearTimeout(pending.timer)
    pending.timer = setTimeout(() => {
      flushBot(bid)
    }, throttleMs)
    return true
  }

  function reset(): void {
    for (const pending of pendingByBot.values()) {
      if (pending.timer) clearTimeout(pending.timer)
    }
    pendingByBot.clear()
    seenFsToolCallIds.clear()
    listenersByBot.clear()
  }

  return {
    subscribe,
    observeCompletedToolCall,
    reset,
  }
}

export const defaultFsBeaconBus = createFsBeaconBus()
