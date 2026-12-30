import { create } from 'zustand'
import {
  MAX_STREAM_LOG_LINES,
  apiErrorCorrelation,
  clearActiveBotOperationsByPrefix,
  formatDependencyVersion,
  getCurrentTeamId,
  hasActiveBotOperation,
  isApiErrorAnswered,
  isApiErrorCode,
  onAuthSessionCleared,
  registerActiveBotOperation,
  resolveApiErrorMessage,
  streamDependencyOperation,
  unregisterActiveBotOperation,
  type DependencyItem,
  type DependencyOperationAction,
  type ErrorCorrelation,
  type StreamLogLine,
  type StreamOperationStatus,
} from '@/data'
import { getMessages } from '@/infra/i18n'

export interface DependencyOperation {
  readonly key: string
  readonly botId: string
  readonly teamId: string
  readonly item: DependencyItem
  readonly action: DependencyOperationAction
  readonly version: string
  readonly definitionRevision: string
  readonly prerequisiteRevisions?: Record<string, string>
  readonly status: StreamOperationStatus
  readonly lines: StreamLogLine[]
  readonly error: string
  readonly errorDetails?: ErrorCorrelation
  readonly resultVersion: string
  readonly entrypoint: string
}

export interface StartDependencyOperationInput {
  readonly botId: string
  readonly teamId?: string
  readonly item: DependencyItem
  readonly action: DependencyOperationAction
  readonly version?: string
  readonly definitionRevision?: string
  readonly prerequisiteRevisions?: Record<string, string>
  readonly onSettle?: (operation: DependencyOperation, viewed: boolean) => void
  readonly onBackgroundDone?: (operation: DependencyOperation) => void
}

export type StartDependencyOperationResult =
  | { readonly kind: 'started'; readonly operation: DependencyOperation }
  | { readonly kind: 'running'; readonly operation: DependencyOperation }
  | { readonly kind: 'busy'; readonly operation?: DependencyOperation }
  | { readonly kind: 'invalid' }

const DEP_LOCK_PREFIX = 'dep:'

function depLockId(key: string): string {
  return `${DEP_LOCK_PREFIX}${key}`
}

export function dependencyOperationKey(botId: string, depId: string): string {
  return `${botId}/${depId}`
}

const controllers = new Map<string, AbortController>()
const viewers = new Map<string, Set<string>>()
const callbacks = new Map<
  string,
  {
    onSettle?: (operation: DependencyOperation, viewed: boolean) => void
    onBackgroundDone?: (operation: DependencyOperation) => void
  }
>()
let lineSeq = 0

export interface DependencyOperationsStoreState {
  readonly operations: Record<string, DependencyOperation>
  readonly get: (botId: string, depId: string | undefined) => DependencyOperation | undefined
  readonly runningFor: (botId: string) => DependencyOperation | undefined
  readonly isViewed: (key: string) => boolean
  readonly view: (key: string, viewerId: string) => void
  readonly unview: (key: string, viewerId: string) => void
  readonly start: (input: StartDependencyOperationInput) => StartDependencyOperationResult
  readonly retry: (key: string) => boolean
  readonly forget: (key: string) => void
  readonly reset: () => void
}

export const useDependencyOperationsStore = create<DependencyOperationsStoreState>((set, get) => {
  function patchOperation(
    key: string,
    updater: (current: DependencyOperation) => DependencyOperation,
  ): void {
    set((state) => {
      const current = state.operations[key]
      if (!current) return state
      return {
        operations: {
          ...state.operations,
          [key]: updater(current),
        },
      }
    })
  }

  function pushLine(key: string, stream: StreamLogLine['stream'], data: string): void {
    patchOperation(key, (op) => {
      const nextLines = [...op.lines, { id: ++lineSeq, stream, data }]
      if (nextLines.length > MAX_STREAM_LOG_LINES) {
        nextLines.splice(0, nextLines.length - MAX_STREAM_LOG_LINES)
      }
      return { ...op, lines: nextLines }
    })
  }

  function settle(key: string): void {
    const op = get().operations[key]
    if (!op) return
    unregisterActiveBotOperation(op.botId, depLockId(key))
    const viewed = get().isViewed(key)
    const cb = callbacks.get(key)
    cb?.onSettle?.(op, viewed)
    if (!viewed) {
      cb?.onBackgroundDone?.(op)
      get().forget(key)
    }
  }

  async function executeOperation(key: string, signal: AbortSignal): Promise<void> {
    const initial = get().operations[key]
    if (!initial) return
    try {
      const stream = streamDependencyOperation(
        initial.botId,
        initial.item.id ?? '',
        initial.action,
        {
          version: initial.version || undefined,
          definitionRevision: initial.definitionRevision || undefined,
          prerequisiteRevisions: initial.prerequisiteRevisions,
          teamId: initial.teamId || undefined,
          signal,
        },
      )

      for await (const event of stream) {
        if (signal.aborted) return
        switch (event.type) {
          case 'started': {
            const revision = event.definition_revision?.trim()
            if (revision) {
              patchOperation(key, (cur) => ({ ...cur, definitionRevision: revision }))
            }
            break
          }
          case 'log': {
            pushLine(key, event.stream === 'stderr' ? 'stderr' : 'stdout', event.data)
            break
          }
          case 'done': {
            const entrypoint = Object.values(event.entrypoints ?? {})[0] ?? ''
            patchOperation(key, (cur) => ({
              ...cur,
              status: 'done',
              resultVersion: formatDependencyVersion(event.version),
              entrypoint,
            }))
            break
          }
          case 'error': {
            const unknown = event.code === 'workspace_dependency_operation_unknown'
            const m = getMessages()
            patchOperation(key, (cur) => ({
              ...cur,
              status: unknown ? 'unknown' : 'error',
              error: unknown
                ? m.bots_dependencies_progress_unknownHint()
                : event.message || m.bots_dependencies_progress_failedTitle(),
              errorDetails: apiErrorCorrelation(event),
            }))
            break
          }
          default:
            break
        }
      }

      const afterStream = get().operations[key]
      if (afterStream?.status === 'running') {
        patchOperation(key, (cur) => ({
          ...cur,
          status: 'unknown',
          error: getMessages().bots_dependencies_progress_unknownHint(),
        }))
      }
    } catch (error) {
      if (signal.aborted) return
      const current = get().operations[key]
      if (!current || current.status !== 'running') return
      const unknown =
        isApiErrorCode(error, 'workspace_dependency_operation_unknown') || !isApiErrorAnswered(error)
      const m = getMessages()
      patchOperation(key, (cur) => ({
        ...cur,
        status: unknown ? 'unknown' : 'error',
        error: unknown
          ? m.bots_dependencies_progress_unknownHint()
          : resolveApiErrorMessage(error, m.bots_dependencies_progress_failedTitle()),
        errorDetails: apiErrorCorrelation(error),
      }))
    } finally {
      if (!signal.aborted) {
        settle(key)
      }
    }
  }

  function runKey(key: string): void {
    const op = get().operations[key]
    if (!op) return
    controllers.get(key)?.abort()
    const controller = new AbortController()
    controllers.set(key, controller)
    registerActiveBotOperation(op.botId, depLockId(key))
    patchOperation(key, (cur) => ({
      ...cur,
      status: 'running',
      lines: [],
      error: '',
      errorDetails: undefined,
      resultVersion: '',
      entrypoint: '',
    }))
    void executeOperation(key, controller.signal)
  }

  return {
    operations: {},

    get: (botId, depId) => {
      if (!botId || !depId) return undefined
      return get().operations[dependencyOperationKey(botId, depId)]
    },

    runningFor: (botId) => {
      for (const op of Object.values(get().operations)) {
        if (op.botId === botId && op.status === 'running') return op
      }
      return undefined
    },

    isViewed: (key) => (viewers.get(key)?.size ?? 0) > 0,

    view: (key, viewerId) => {
      if (!key.trim() || !viewerId.trim()) return
      let setForKey = viewers.get(key)
      if (!setForKey) {
        setForKey = new Set()
        viewers.set(key, setForKey)
      }
      setForKey.add(viewerId)
    },

    unview: (key, viewerId) => {
      const setForKey = viewers.get(key)
      if (!setForKey) return
      setForKey.delete(viewerId)
      if (setForKey.size > 0) return
      viewers.delete(key)
      const op = get().operations[key]
      if (op && op.status !== 'running') {
        get().forget(key)
      }
    },

    start: (input) => {
      const depId = input.item.id?.trim() ?? ''
      if (!input.botId.trim() || !depId) return { kind: 'invalid' }
      const key = dependencyOperationKey(input.botId, depId)
      const existing = get().operations[key]
      if (existing?.status === 'running') {
        return { kind: 'running', operation: existing }
      }
      const other = get().runningFor(input.botId)
      if (other || hasActiveBotOperation(input.botId, depLockId(key))) {
        return { kind: 'busy', operation: other }
      }

      const previousViewers = viewers.get(key)
      get().forget(key)
      if (previousViewers?.size) {
        viewers.set(key, previousViewers)
      }

      const operation: DependencyOperation = {
        key,
        botId: input.botId,
        teamId: input.teamId ?? getCurrentTeamId(),
        item: input.item,
        action: input.action,
        version: input.version?.trim() ?? '',
        definitionRevision:
          input.definitionRevision?.trim() || input.item.definition_revision?.trim() || '',
        prerequisiteRevisions: input.prerequisiteRevisions,
        status: 'running',
        lines: [],
        error: '',
        resultVersion: '',
        entrypoint: '',
      }

      callbacks.set(key, {
        onSettle: input.onSettle,
        onBackgroundDone: input.onBackgroundDone,
      })

      set((state) => ({
        operations: { ...state.operations, [key]: operation },
      }))
      runKey(key)
      return { kind: 'started', operation }
    },

    retry: (key) => {
      const op = get().operations[key]
      if (!op || op.status !== 'error') return false
      if (get().runningFor(op.botId) || hasActiveBotOperation(op.botId, depLockId(key))) {
        return false
      }
      runKey(key)
      return true
    },

    forget: (key) => {
      const existing = get().operations[key]
      if (existing) {
        unregisterActiveBotOperation(existing.botId, depLockId(key))
      }
      controllers.get(key)?.abort()
      controllers.delete(key)
      viewers.delete(key)
      callbacks.delete(key)
      set((state) => {
        if (!(key in state.operations)) return state
        const next = { ...state.operations }
        delete next[key]
        return { operations: next }
      })
    },

    reset: () => {
      for (const controller of controllers.values()) {
        controller.abort()
      }
      controllers.clear()
      viewers.clear()
      callbacks.clear()
      clearActiveBotOperationsByPrefix(DEP_LOCK_PREFIX)
      set({ operations: {} })
    },
  }
})

onAuthSessionCleared(() => {
  useDependencyOperationsStore.getState().reset()
})
