export type CommandScopeKey = `session:${string}:${string}` | `composer:${string}:${string}`

export function sessionCommandScopeKey(botId: string, sessionId: string): CommandScopeKey {
  return `session:${botId.trim()}:${sessionId.trim()}`
}

export function composerCommandScopeKey(botId: string, composerScope: string): CommandScopeKey {
  return `composer:${botId.trim()}:${composerScope.trim()}`
}

export interface CommandEventRecord {
  invocationId: string
  type: 'pending' | 'command_result' | 'command_error'
  command?: string
  message?: string
  payload?: unknown
  timestamp: number
}

export interface CommandEventScopeRef {
  botId: string
  sessionId?: string | null
  composerScope?: string | null
}

export function resolveCommandScopeKey(scope: CommandEventScopeRef): CommandScopeKey | null {
  const botId = scope.botId.trim()
  if (!botId) return null
  const sessionId = scope.sessionId?.trim() ?? ''
  if (sessionId) return sessionCommandScopeKey(botId, sessionId)
  const composerScope = scope.composerScope?.trim() ?? ''
  if (composerScope) return composerCommandScopeKey(botId, composerScope)
  return null
}

export interface CommandEventRegistry {
  beginCommandEvent: (scope: CommandEventScopeRef, invocationId: string, command?: string) => CommandScopeKey | null
  recordCommandEvent: (
    scope: CommandEventScopeRef,
    event: {
      invocation_id?: string
      type: 'command_result' | 'command_error'
      terminal?: boolean
      message?: string
      payload?: unknown
    },
  ) => boolean
  rescopeSessionCommandEventToComposer: (
    botId: string,
    sessionId: string,
    composerScope: string,
  ) => boolean
  getCommandEvent: (scope: CommandEventScopeRef) => CommandEventRecord | undefined
  clearCommandEvent: (scope: CommandEventScopeRef) => void
  reset: () => void
}

export function createCommandEventRegistry(): CommandEventRegistry {
  const eventsByScope = new Map<CommandScopeKey, CommandEventRecord>()
  const activeInvocationByScope = new Map<CommandScopeKey, string>()
  const supersededByScope = new Map<CommandScopeKey, Set<string>>()

  function markSuperseded(key: CommandScopeKey, invocationId: string) {
    let set = supersededByScope.get(key)
    if (!set) {
      set = new Set<string>()
      supersededByScope.set(key, set)
    } else if (set.size >= 32) {
      const oldest = set.values().next().value
      if (oldest !== undefined) set.delete(oldest)
    }
    set.add(invocationId)
  }

  function beginCommandEvent(
    scope: CommandEventScopeRef,
    invocationId: string,
    command?: string,
  ): CommandScopeKey | null {
    const key = resolveCommandScopeKey(scope)
    const id = invocationId.trim()
    if (!key || !id) return null
    const previousActive = activeInvocationByScope.get(key)
    if (previousActive && previousActive !== id) {
      markSuperseded(key, previousActive)
    }
    activeInvocationByScope.set(key, id)
    eventsByScope.set(key, {
      invocationId: id,
      type: 'pending',
      command,
      timestamp: Date.now(),
    })
    return key
  }

  function recordCommandEvent(
    scope: CommandEventScopeRef,
    event: {
      invocation_id?: string
      type: 'command_result' | 'command_error'
      terminal?: boolean
      message?: string
      payload?: unknown
    },
  ): boolean {
    const key = resolveCommandScopeKey(scope)
    if (!key) return false
    const invocationId = event.invocation_id?.trim() ?? ''
    const activeId = activeInvocationByScope.get(key)
    if (activeId && invocationId && activeId !== invocationId) {
      return false
    }
    if (invocationId && supersededByScope.get(key)?.has(invocationId)) {
      return false
    }
    const nextId = invocationId || activeId || ''
    const isTerminal = event.terminal !== false
    if (isTerminal) {
      activeInvocationByScope.delete(key)
    } else if (nextId) {
      activeInvocationByScope.set(key, nextId)
    }
    const previousRecord = eventsByScope.get(key)
    eventsByScope.set(key, {
      invocationId: nextId,
      type: event.type,
      command: previousRecord && previousRecord.invocationId === nextId ? previousRecord.command : undefined,
      message: event.message,
      payload: event.payload,
      timestamp: Date.now(),
    })
    return true
  }

  function rescopeSessionCommandEventToComposer(
    botId: string,
    sessionId: string,
    composerScope: string,
  ): boolean {
    const fromKey = sessionCommandScopeKey(botId, sessionId)
    const toKey = composerCommandScopeKey(botId, composerScope)
    const existing = eventsByScope.get(fromKey)
    const activeId = activeInvocationByScope.get(fromKey)
    const superseded = supersededByScope.get(fromKey)
    if (!existing && !activeId) return false
    if (existing) {
      eventsByScope.set(toKey, existing)
      eventsByScope.delete(fromKey)
    }
    if (activeId) {
      activeInvocationByScope.set(toKey, activeId)
      activeInvocationByScope.delete(fromKey)
    }
    if (superseded) {
      supersededByScope.set(toKey, superseded)
      supersededByScope.delete(fromKey)
    }
    return true
  }

  function getCommandEvent(scope: CommandEventScopeRef): CommandEventRecord | undefined {
    const key = resolveCommandScopeKey(scope)
    return key ? eventsByScope.get(key) : undefined
  }

  function clearCommandEvent(scope: CommandEventScopeRef): void {
    const key = resolveCommandScopeKey(scope)
    if (!key) return
    eventsByScope.delete(key)
    activeInvocationByScope.delete(key)
    supersededByScope.delete(key)
  }

  function reset(): void {
    eventsByScope.clear()
    activeInvocationByScope.clear()
    supersededByScope.clear()
  }

  return {
    beginCommandEvent,
    recordCommandEvent,
    rescopeSessionCommandEventToComposer,
    getCommandEvent,
    clearCommandEvent,
    reset,
  }
}

export type ParsedSlashCommand =
  | { kind: 'new'; sessionMode: 'chat' | 'discuss'; agentId?: string }
  | { kind: 'help'; topic?: string }
  | { kind: 'skill'; skillName: string; args: string }
  | { kind: 'permission'; mode: string }
  | { kind: 'compact'; instructions?: string }

export function parseSlashCommand(rawInput: string): ParsedSlashCommand | null {
  const trimmed = rawInput.trim()
  if (!trimmed.startsWith('/')) return null

  const match = /^\/([a-z0-9_-]+)(?:\s+([\s\S]*))?$/i.exec(trimmed)
  if (!match) return null

  const name = match[1]!.toLowerCase()
  const rest = (match[2] ?? '').trim()

  switch (name) {
    case 'new': {
      const tokens = rest ? rest.split(/\s+/).filter(Boolean) : []
      let sessionMode: 'chat' | 'discuss' = 'chat'
      let agentId: string | undefined
      if (tokens[0] === 'chat' || tokens[0] === 'discuss') {
        sessionMode = tokens[0]
        agentId = tokens[1]
      } else if (tokens[0]) {
        agentId = tokens[0]
      }
      return { kind: 'new', sessionMode, agentId }
    }
    case 'help':
      return { kind: 'help', topic: rest || undefined }
    case 'skill': {
      if (!rest) return { kind: 'skill', skillName: 'list', args: '' }
      const spaceIdx = rest.search(/\s/)
      if (spaceIdx === -1) {
        return { kind: 'skill', skillName: rest, args: '' }
      }
      return {
        kind: 'skill',
        skillName: rest.slice(0, spaceIdx),
        args: rest.slice(spaceIdx + 1).trim(),
      }
    }
    case 'permission':
      return { kind: 'permission', mode: rest }
    case 'compact':
      return { kind: 'compact', instructions: rest || undefined }
    default:
      return null
  }
}

export function isQuickActionSlashCommand(text: string): boolean {
  const parsed = parseSlashCommand(text)
  if (!parsed) return false
  if (parsed.kind === 'skill') {
    return parsed.skillName.toLowerCase() === 'list' && !parsed.args
  }
  return parsed.kind === 'help' || parsed.kind === 'permission'
}
