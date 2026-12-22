import { createInvocationId } from '@memohai/core/chat-engine'
import { currentWorkspaceSessionKey } from '@/data'
import { isQuickActionSlashCommand, parseSlashCommand } from '../composer/commands'

export type SessionQueueKind = 'steer' | 'follow-up'

export interface QueueRetry {
  readonly kind: SessionQueueKind
  readonly invocationId: string
}

export type ComposerSubmitMode = 'new' | 'quick-action' | 'steer' | 'follow-up' | 'message'

export interface ParsedSessionQueueCommand {
  kind: SessionQueueKind
  text: string
  commandName: 'steer' | 'queue'
}

export interface ParseSessionQueueCommandOptions {
  /**
   * Slash command names advertised by the active ACP / external agent runtime.
   * When present, ACP commands take precedence and are NOT hijacked as queue commands.
   */
  acpCommandNames?: readonly string[]
}

export function parseSessionQueueCommand(
  rawText: string,
  options: ParseSessionQueueCommandOptions = {},
): ParsedSessionQueueCommand | null {
  const trimmed = rawText.trim()
  if (!trimmed.startsWith('/')) return null

  const match = /^\/(steer|queue)(?:\s+([\s\S]*))?$/i.exec(trimmed)
  if (!match) return null

  const commandName = match[1]!.toLowerCase() as 'steer' | 'queue'
  const acpSet = new Set(
    (options.acpCommandNames ?? []).map((name) => name.trim().replace(/^\/+/, '').toLowerCase()),
  )
  if (acpSet.has(commandName)) {
    return null
  }

  const body = (match[2] ?? '').trim()
  if (!body) return null

  return {
    kind: commandName === 'steer' ? 'steer' : 'follow-up',
    text: body,
    commandName,
  }
}

export function isBareSessionQueueCommand(
  rawText: string,
  options: ParseSessionQueueCommandOptions = {},
): SessionQueueKind | null {
  const trimmed = rawText.trim()
  const match = /^\/(steer|queue)$/i.exec(trimmed)
  if (!match) return null

  const commandName = match[1]!.toLowerCase() as 'steer' | 'queue'
  const acpSet = new Set(
    (options.acpCommandNames ?? []).map((name) => name.trim().replace(/^\/+/, '').toLowerCase()),
  )
  if (acpSet.has(commandName)) {
    return null
  }
  return commandName === 'steer' ? 'steer' : 'follow-up'
}

export function queueSubmissionKey(botId: string, sessionId: string, kind: SessionQueueKind, text: string) {
  return JSON.stringify([currentWorkspaceSessionKey(), botId, sessionId, kind, text.trim()])
}

export function resolveComposerSubmitMode(
  rawText: string,
  options: {
    isStreaming: boolean
    acpCommandNames?: readonly string[]
    retry?: { gate: SessionQueueSubmissionGate; botId: string; sessionId?: string | null }
    restored?: QueueRetry
  },
): ComposerSubmitMode {
  const trimmed = rawText.trim()
  if (options.restored) return options.restored.kind
  if (parseSlashCommand(trimmed)?.kind === 'new') return 'new'
  if (isQuickActionSlashCommand(trimmed)) return 'quick-action'
  const queueCommand = parseSessionQueueCommand(trimmed, options)
  if (queueCommand) return queueCommand.kind
  const bareQueueCommand = isBareSessionQueueCommand(trimmed, options)
  if (bareQueueCommand) return bareQueueCommand
  if (options.isStreaming) return 'follow-up'
  // When a response finishes while the queue acknowledgement is missing,
  // retry the same invocation instead of sending a second turn over the socket.
  const retry = options.retry
  if (retry?.sessionId && retry.gate.matches(queueSubmissionKey(retry.botId, retry.sessionId, 'follow-up', trimmed))) {
    return 'follow-up'
  }
  return 'message'
}

export interface SessionQueueSubmissionGateOptions {
  createInvocationId?: () => string
}

/**
 * Idempotent mutual-exclusion gate for submitting steer/follow-up queue items.
 * - Rejects concurrent submissions while one is in flight.
 * - Preserves the same `invocationId` when a submission fails so retries with
 *   the same payload are deduplicated server-side.
 * - Clears the retained `invocationId` on success or when payload fingerprint changes.
 */
export class SessionQueueSubmissionGate {
  private inFlight = false
  private retainedInvocationId: string | null = null
  private retainedFingerprint: string | null = null
  private readonly createInvocationId: () => string

  constructor(options: SessionQueueSubmissionGateOptions = {}) {
    this.createInvocationId = options.createInvocationId ?? createInvocationId
  }

  get isSubmitting(): boolean {
    return this.inFlight
  }

  matches(fingerprint: string) {
    return this.retainedFingerprint === fingerprint
  }

  get pendingInvocationId(): string | null {
    return this.retainedInvocationId
  }

  async submit<T>(
    fingerprint: string,
    execute: (invocationId: string) => Promise<T>,
    restoredId?: string,
  ): Promise<{ accepted: true; invocationId: string; result: T } | { accepted: false; reason: 'busy' }> {
    if (this.inFlight) {
      return { accepted: false, reason: 'busy' }
    }

    const invocationId = restoredId ?? (
      this.retainedInvocationId && this.retainedFingerprint === fingerprint
        ? this.retainedInvocationId
        : this.createInvocationId()
    )

    this.retainedInvocationId = invocationId
    this.retainedFingerprint = fingerprint
    this.inFlight = true

    try {
      const result = await execute(invocationId)
      this.retainedInvocationId = null
      this.retainedFingerprint = null
      return { accepted: true, invocationId, result }
    } finally {
      this.inFlight = false
    }
  }

  reset(): void {
    this.inFlight = false
    this.retainedInvocationId = null
    this.retainedFingerprint = null
  }
}
