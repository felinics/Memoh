export interface ProcessBlockIdentity {
  readonly type: string
  readonly id: number
}

const MAX_OPEN_STATES = 2048
const openState = new Map<string, boolean>()

/**
 * Stable scope+block key shared across live-streaming and settled history turns
 * so collapse state and client-measured reasoning durations survive turn handover.
 */
export function processBlockKey(messageId: string, block: ProcessBlockIdentity): string {
  const scope = messageId.trim()
  if (!scope) return ''
  return `${scope.length}:${scope}/${block.type}:${block.id}`
}

export function getCollapseOpen(key: string): boolean | undefined {
  if (!key) return undefined
  const value = openState.get(key)
  if (value !== undefined) {
    openState.delete(key)
    openState.set(key, value)
  }
  return value
}

export function setCollapseOpen(key: string, open: boolean): void {
  if (!key) return
  openState.delete(key)
  openState.set(key, open)
  while (openState.size > MAX_OPEN_STATES) {
    const oldest = openState.keys().next().value
    if (oldest === undefined) break
    openState.delete(oldest)
  }
}

export function toolCollapseKey(messageId: string, block: ProcessBlockIdentity): string {
  const key = processBlockKey(messageId, block)
  return key ? `tool/${key}` : ''
}

export function reasoningCollapseKey(messageId: string, block: ProcessBlockIdentity): string {
  const key = processBlockKey(messageId, block)
  return key ? `reasoning/${key}` : ''
}

export function groupCollapseKey(
  messageId: string,
  items: readonly ProcessBlockIdentity[],
): string {
  const first = items[0]
  if (!first) return ''
  const key = processBlockKey(messageId, first)
  return key ? `group/${key}` : ''
}
