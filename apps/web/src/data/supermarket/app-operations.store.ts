import { create } from 'zustand'
import { getBotsByBotIdApps } from '@memohai/sdk'
import { getMessages } from '@/infra/i18n'
import { dataPlaneTeamHeaders, getCurrentTeamId } from '../transport/client'
import {
  apiErrorCorrelation,
  apiErrorStatus,
  isApiErrorAnswered,
  resolveApiErrorMessage,
  type ErrorCorrelation,
} from '../transport/errors'
import { onAuthSessionCleared, registerTeamSwitchHook } from '../sync/auth-session'
import { appQueryClient } from '../sync/query-client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { agentKeys } from '../bots/agents.queries'
import { containerKeys } from '../bots/container.queries'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import {
  MAX_STREAM_LOG_LINES,
  clearActiveBotOperationsByPrefix,
  hasActiveBotOperation,
  pollUntilReconciled,
  registerActiveBotOperation,
  unregisterActiveBotOperation,
  type StreamLogLine,
  type StreamOperationStatus,
} from '../transport/stream-operation'
import {
  integrationKeys,
  openAppInstallStream,
  openAppRemoveStream,
  openAppResumeStream,
  openAppUpdateStream,
  type IntegrationSseEvent,
} from '../integrations/integrations.queries'
import type { AppConnectorPlan } from './app-connectors'
import type { AppRemovalPreview } from './helpers'
import { resolveCatalogErrorCode } from './app-errors'
import {
  completeAppOperation,
  recoverAppOperation,
  retainErrorDetails,
} from './app-recovery'

export type AppStepKind = 'app' | 'dependency' | 'skills' | 'connector'
export type AppOperationAction = 'install' | 'update' | 'resume' | 'remove'

export interface AppInstallTarget {
  registryId: string
  appId: string
  revision: string
}

export interface AppUpdateSelection {
  release: boolean
  dependencies: string[]
}

export interface AppOperationStep {
  kind: AppStepKind
  id: string
  status: string
  version: string
  message: string
}

export interface PendingConnectorAuth {
  botId: string
  installationId: string
  connectorTypes: string[]
  preopenedPopup: Window | null
}

export interface AppRemovalChoice {
  readonly preview: AppRemovalPreview
  readonly removeUnreferencedRequired: boolean
}

export interface AppOperation {
  key: string
  botId: string
  teamId: string
  actorScope: string
  registryId: string
  appId: string
  installationId: string
  name: string
  action: AppOperationAction
  install?: AppInstallTarget
  connectorPlan?: AppConnectorPlan
  update?: AppUpdateSelection
  removal?: AppRemovalChoice
  requiresReview?: boolean
  status: StreamOperationStatus
  result: string
  version: string
  steps: AppOperationStep[]
  lines: StreamLogLine[]
  error: string
  errorDetails?: ErrorCorrelation
}

export interface StartAppOperationInput {
  botId: string
  teamId?: string
  registryId: string
  appId: string
  installationId?: string
  name: string
  action: AppOperationAction
  install?: AppInstallTarget
  connectorPlan?: AppConnectorPlan
  update?: AppUpdateSelection
  removal?: AppRemovalChoice
  onSettle?: (operation: AppOperation, viewed: boolean) => void
  onBackgroundDone?: (operation: AppOperation) => void
}

export type StartAppOperationResult =
  | { kind: 'started'; operation: AppOperation }
  | { kind: 'running'; operation: AppOperation }
  | { kind: 'busy'; operation?: AppOperation }
  | { kind: 'invalid' }

const APP_LOCK_PREFIX = 'app:'

function appLockId(key: string): string {
  return `${APP_LOCK_PREFIX}${key}`
}

export function appOperationKey(botId: string, registryId: string, appId: string): string {
  return `${botId}/${registryId}/${appId}`
}

const RECONCILE_POLL_MS = 3_000
const RECONCILE_MAX_MS = 10 * 60_000

const controllers = new Map<string, AbortController>()
const viewers = new Map<string, Set<string>>()
const callbacks = new Map<
  string,
  {
    onSettle?: (operation: AppOperation, viewed: boolean) => void
    onBackgroundDone?: (operation: AppOperation) => void
  }
>()
let lineSeq = 0

export interface AppOperationsStoreState {
  operations: Record<string, AppOperation>
  pendingConnectorAuth: Record<string, PendingConnectorAuth>
  get: (botId: string, registryId: string | undefined, appId: string | undefined) => AppOperation | undefined
  runningFor: (botId: string) => AppOperation | undefined
  isViewed: (key: string) => boolean
  view: (key: string, viewerId: string) => void
  unview: (key: string, viewerId: string) => void
  start: (input: StartAppOperationInput) => StartAppOperationResult
  retry: (key: string) => boolean
  forget: (key: string) => void
  setPendingConnectorAuth: (key: string, auth: PendingConnectorAuth | null) => void
  clearPendingConnectorAuth: (key: string) => void
  reset: () => void
}

function mergeCorrelation(current: ErrorCorrelation | undefined, source: unknown): ErrorCorrelation | undefined {
  const details = apiErrorCorrelation(source)
  if (!details.requestId && !details.traceId) return current
  return {
    requestId: details.requestId ?? current?.requestId,
    traceId: details.traceId ?? current?.traceId,
  }
}

function upsertStep(
  steps: AppOperationStep[],
  kind: AppStepKind,
  id: string,
  patch: Partial<AppOperationStep>,
): AppOperationStep[] {
  const idx = steps.findIndex((entry) => entry.kind === kind && entry.id === id)
  if (idx === -1) {
    return [...steps, { kind, id, status: 'running', version: '', message: '', ...patch }]
  }
  // A release update may first upgrade a selected dependency, then link
  // the same dependency. Relinking cannot undo a failed upgrade.
  const previous = steps[idx]!
  if (previous.status === 'failed' || (previous.status === 'updated' && patch.status !== 'failed')) {
    return steps
  }
  const next = [...steps]
  next[idx] = { ...previous, ...patch }
  return next
}

async function openOperationStream(
  operation: AppOperation,
  signal: AbortSignal,
  onResponse: (response: Response) => void,
) {
  const opts = { signal, teamId: operation.teamId || undefined, onResponse }
  switch (operation.action) {
    case 'install': {
      const install = operation.install
      if (!install) throw new Error('install target is required')
      return openAppInstallStream(
        operation.botId,
        {
          registry_id: install.registryId,
          app_id: install.appId,
          revision: install.revision,
        },
        opts,
      )
    }
    case 'update': {
      const update = operation.update
      if (!update) throw new Error('update selection is required')
      return openAppUpdateStream(
        operation.botId,
        {
          registry_id: operation.registryId,
          app_id: operation.appId,
          release: update.release,
          dependencies: update.dependencies,
        },
        opts,
      )
    }
    case 'resume':
      if (!operation.installationId) throw new Error('installation id is required')
      return openAppResumeStream(operation.botId, operation.installationId, opts)
    case 'remove':
      if (!operation.installationId) throw new Error('installation id is required')
      return openAppRemoveStream(
        operation.botId,
        operation.installationId,
        operation.removal?.removeUnreferencedRequired ? { remove_unreferenced_required: true } : undefined,
        opts,
      )
  }
}

export const useAppOperationsStore = create<AppOperationsStoreState>((set, get) => {
  function patchOperation(key: string, updater: (op: AppOperation) => AppOperation): void {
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

  async function reconcileOperation(key: string, signal: AbortSignal): Promise<boolean> {
    pushLine(key, 'stderr', getMessages().apps_progress_reconnecting())
    return pollUntilReconciled({
      intervalMs: RECONCILE_POLL_MS,
      maxMs: RECONCILE_MAX_MS,
      signal,
      check: async () => {
        const op = get().operations[key]
        if (!op) return true
        try {
          const { data } = await getBotsByBotIdApps({
            path: { bot_id: op.botId },
            headers: dataPlaneTeamHeaders(op.teamId || undefined),
            signal,
            throwOnError: true,
          })
          if (signal.aborted) return false
          const recovered = recoverAppOperation(op, data?.items)
          if (!recovered) return false
          patchOperation(key, () => recovered)
          return true
        } catch {
          return false
        }
      },
    })
  }

  function settle(key: string, submitted: boolean): void {
    const op = get().operations[key]
    if (!op) return
    unregisterActiveBotOperation(op.botId, appLockId(key))
    // Every entry point can change the same workspace. Even an interrupted
    // or failed install may have applied a subset of the release.
    if (submitted) {
      const { teamId, botId } = op
      for (const queryKey of [
        integrationKeys.appsList(teamId, botId),
        [QUERY_KEY_HEADS.apps, 'detail', teamId, botId],
        integrationKeys.botDependencies(teamId, botId),
        integrationKeys.connectors(teamId, botId),
        agentKeys.list(teamId, botId),
        containerKeys.skills(teamId, botId),
      ]) {
        void appQueryClient.invalidateQueries({ queryKey })
      }
    }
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
    let origin: ErrorCorrelation | undefined
    let submitted = false
    try {
      submitted = true
      const { stream } = await openOperationStream(initial, signal, (response) => {
        if (!signal.aborted) origin = mergeCorrelation(origin, { headers: response.headers })
      })
      for await (const raw of stream) {
        if (signal.aborted) return
        const event = raw as IntegrationSseEvent
        switch (event.type) {
          case 'started': {
            origin = mergeCorrelation(origin, event)
            const version = typeof event.version === 'string' ? event.version : ''
            if (version) patchOperation(key, (cur) => ({ ...cur, version }))
            break
          }
          case 'step': {
            const kind = event.kind as AppStepKind
            const id = typeof event.id === 'string' ? event.id : ''
            if (kind && id) {
              patchOperation(key, (cur) => ({
                ...cur,
                steps: upsertStep(cur.steps, kind, id, { status: 'running' }),
              }))
            }
            break
          }
          case 'log': {
            const streamKind = event.stream === 'stderr' ? 'stderr' : 'stdout'
            const data = typeof event.data === 'string' ? event.data : ''
            pushLine(key, streamKind, data)
            break
          }
          case 'step_done': {
            const kind = event.kind as AppStepKind
            const id = typeof event.id === 'string' ? event.id : ''
            const status = typeof event.status === 'string' ? event.status : ''
            const version = typeof event.version === 'string' ? event.version : ''
            const code = typeof event.code === 'string' ? event.code : ''
            const message = resolveCatalogErrorCode(code) || (typeof event.message === 'string' ? event.message : '')
            if (kind && id && status) {
              if (status === 'failed' && !origin) origin = mergeCorrelation(origin, event)
              patchOperation(key, (cur) => {
                const next = { ...cur, steps: upsertStep(cur.steps, kind, id, { status, version, message }) }
                if (status === 'failed') retainErrorDetails(next, event)
                return next
              })
            }
            break
          }
          case 'done': {
            const current = get().operations[key]
            if (!current) return
            const next = { ...current }
            if (!completeAppOperation(next, typeof event.status === 'string' ? event.status : '')) break
            if (typeof event.version === 'string' && event.version) next.version = event.version
            if (next.result === 'partial' && !next.errorDetails) retainErrorDetails(next, event)
            patchOperation(key, () => next)
            return
          }
          case 'error': {
            const message =
              typeof event.message === 'string' && event.message.trim()
                ? event.message
                : getMessages().apps_progress_failedTitle()
            patchOperation(key, (cur) => {
              const next: AppOperation = { ...cur, status: 'error', error: message }
              retainErrorDetails(next, event)
              return next
            })
            return
          }
          default:
            break
        }
      }
    } catch (error) {
      if (signal.aborted) return
      const status = apiErrorStatus(error)
      if (isApiErrorAnswered(error) && status !== undefined && status < 500 && status !== 408) {
        patchOperation(key, (cur) => {
          const next: AppOperation = {
            ...cur,
            status: 'error',
            error: resolveApiErrorMessage(error, getMessages().apps_progress_failedTitle()),
          }
          retainErrorDetails(next, error)
          return next
        })
        return
      }
      if (!origin) origin = mergeCorrelation(origin, error)
    } finally {
      if (!signal.aborted && get().operations[key]?.status === 'running') {
        const confirmed = await reconcileOperation(key, signal)
        if (!signal.aborted && !confirmed) {
          patchOperation(key, (cur) => ({
            ...cur,
            status: 'unknown',
            error: getMessages().apps_progress_unknownHint(),
            errorDetails: cur.errorDetails ?? origin,
          }))
        }
      }
      if (!signal.aborted) settle(key, submitted)
    }
  }

  function runKey(key: string): void {
    const op = get().operations[key]
    if (!op) return
    controllers.get(key)?.abort()
    const controller = new AbortController()
    controllers.set(key, controller)
    registerActiveBotOperation(op.botId, appLockId(key))
    patchOperation(key, (cur) => ({
      ...cur,
      status: 'running',
      result: '',
      version: '',
      steps: [],
      lines: [],
      error: '',
      errorDetails: undefined,
    }))
    void executeOperation(key, controller.signal)
  }

  return {
    operations: {},
    pendingConnectorAuth: {},

    get: (botId, registryId, appId) => {
      if (!botId || !registryId || !appId) return undefined
      return get().operations[appOperationKey(botId, registryId, appId)]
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
      if (!input.botId.trim() || !input.registryId.trim() || !input.appId.trim()) {
        return { kind: 'invalid' }
      }
      if (input.action === 'remove' && !input.installationId) {
        return { kind: 'invalid' }
      }
      const key = appOperationKey(input.botId, input.registryId, input.appId)
      const existing = get().operations[key]
      if (existing?.status === 'running') {
        return { kind: 'running', operation: existing }
      }
      const other = get().runningFor(input.botId)
      if (other || hasActiveBotOperation(input.botId, appLockId(key))) {
        return { kind: 'busy', operation: other }
      }

      const previousViewers = viewers.get(key)
      get().forget(key)
      if (previousViewers?.size) {
        viewers.set(key, previousViewers)
      }

      const teamId = input.teamId ?? getCurrentTeamId()
      const operation: AppOperation = {
        key,
        botId: input.botId,
        teamId,
        actorScope: currentWorkspaceSessionKey(teamId),
        registryId: input.registryId,
        appId: input.appId,
        installationId: input.installationId ?? '',
        name: input.name,
        action: input.action,
        install: input.install,
        connectorPlan: input.connectorPlan,
        update: input.update,
        removal: input.removal,
        status: 'running',
        result: '',
        version: '',
        steps: [],
        lines: [],
        error: '',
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
      if (!op || op.status !== 'error' || op.requiresReview) return false
      if (get().runningFor(op.botId) || hasActiveBotOperation(op.botId, appLockId(key))) {
        return false
      }
      runKey(key)
      return true
    },

    forget: (key) => {
      const existing = get().operations[key]
      if (existing) {
        unregisterActiveBotOperation(existing.botId, appLockId(key))
      }
      controllers.get(key)?.abort()
      controllers.delete(key)
      viewers.delete(key)
      callbacks.delete(key)
      set((state) => {
        if (!(key in state.operations) && !(key in state.pendingConnectorAuth)) return state
        const nextOps = { ...state.operations }
        const nextAuth = { ...state.pendingConnectorAuth }
        delete nextOps[key]
        delete nextAuth[key]
        return { operations: nextOps, pendingConnectorAuth: nextAuth }
      })
    },

    setPendingConnectorAuth: (key, auth) => {
      set((state) => {
        const next = { ...state.pendingConnectorAuth }
        if (auth) next[key] = auth
        else delete next[key]
        return { pendingConnectorAuth: next }
      })
    },

    clearPendingConnectorAuth: (key) => {
      set((state) => {
        if (!(key in state.pendingConnectorAuth)) return state
        const next = { ...state.pendingConnectorAuth }
        delete next[key]
        return { pendingConnectorAuth: next }
      })
    },

    reset: () => {
      for (const controller of controllers.values()) {
        controller.abort()
      }
      controllers.clear()
      viewers.clear()
      callbacks.clear()
      clearActiveBotOperationsByPrefix(APP_LOCK_PREFIX)
      set({ operations: {}, pendingConnectorAuth: {} })
    },
  }
})

onAuthSessionCleared(() => {
  useAppOperationsStore.getState().reset()
})

registerTeamSwitchHook('app-operations', ({ previousTeamId, nextTeamId }) => {
  if (previousTeamId !== nextTeamId) useAppOperationsStore.getState().reset()
})
