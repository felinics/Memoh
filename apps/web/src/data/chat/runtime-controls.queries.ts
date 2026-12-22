import { useIsMutating, useMutation, useQuery } from '@tanstack/react-query'
import {
  getBotsByBotIdSessionsBySessionIdRuntimeControls,
  getBotsByBotIdSessionsBySessionIdRuntimeControlsGoal,
  patchBotsByBotIdSessionsBySessionIdRuntimeControlsMode,
  postBotsByBotIdSessionsBySessionIdRuntimeControlsCommands,
  postBotsByBotIdSessionsBySessionIdRuntimeControlsGoal,
  type ExternalControls,
  type ExternalGoal,
  type HandlersRuntimeCommandResponse,
  type TurnRuntimeCommand,
  type TurnRuntimeMode,
} from '@memohai/sdk'
import { getMessages } from '@/infra/i18n'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { appQueryClient } from '../sync/query-client'
import { createScopedMutation } from '../sync/scoped-mutation'
import { dataPlaneTeamHeaders, getCurrentTeamId, hasWorkspaceScope } from '../transport/client'
import { UserFacingError } from '../transport/errors'
import { sessionKeys } from './sessions.queries'

export interface SessionControlTarget {
  readonly scope: string
  readonly teamId: string
  readonly botId: string
  readonly sessionId: string
}

export interface SessionCommandTarget extends SessionControlTarget {
  readonly controlErrors: number
}

export type SessionCommand = TurnRuntimeCommand & { name: string; kind: NonNullable<TurnRuntimeCommand['kind']> }
export type SessionCommandResult = HandlersRuntimeCommandResponse
export type SessionRuntimeMode = TurnRuntimeMode
type ModeKind = 'permission' | 'plan'

const goalStates = ['active', 'paused', 'blocked', 'usageLimited', 'budgetLimited', 'complete'] as const
export type SessionGoal = ExternalGoal & { objective: string; status: (typeof goalStates)[number] }

export class UnverifiedSessionMode extends UserFacingError {
  constructor(readonly kind: ModeKind) {
    super(getMessages().chat_runtimeModeUnconfirmed())
  }
}

export function sessionControlKey({ teamId, botId, sessionId, scope }: SessionControlTarget) {
  return ['session-runtime-controls', teamId, botId, sessionId, scope] as const
}

function goalKey(target: SessionControlTarget) {
  return [...sessionControlKey(target), 'goal'] as const
}

export function runtimeRequestOptions(target: SessionControlTarget, signal?: AbortSignal, timeoutMs = 15_000) {
  const timeout = AbortSignal.timeout(timeoutMs)
  return {
    path: { bot_id: target.botId, session_id: target.sessionId },
    headers: dataPlaneTeamHeaders(target.teamId),
    signal: signal && typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timeout]) : timeout,
    throwOnError: true,
  } as const
}

export async function readSessionControls(target: SessionControlTarget, signal: AbortSignal) {
  const { data } = await getBotsByBotIdSessionsBySessionIdRuntimeControls(runtimeRequestOptions(target, signal))
  if (!data) throw new Error('RUNTIME_SCOPE_MISMATCH')
  return data
}

export function useSessionControlsQuery(target: SessionControlTarget, enabled: boolean) {
  return useQuery({
    queryKey: sessionControlKey(target),
    queryFn: ({ signal }) => readSessionControls(target, signal),
    enabled: enabled && Boolean(target.scope && target.botId && target.sessionId) && hasWorkspaceScope(target.teamId),
    refetchOnWindowFocus: true,
    staleTime: 0,
    retry: false,
    gcTime: 0,
  })
}

export function sessionCommands(commands: readonly TurnRuntimeCommand[] = []): SessionCommand[] {
  if (!Array.isArray(commands)) return []
  const byName = new Map<string, SessionCommand | null>()
  for (const command of commands) {
    const name = command?.name
    if (typeof name !== 'string' || !name || /^\/|\s/.test(name) || /^(help|new|permission|skill)$/i.test(name)) continue
    const key = name.toLowerCase()
    const known = command.kind === 'read' || command.kind === 'operation' || command.kind === 'turn'
    byName.set(key, byName.has(key) || !known ? null : { ...command, name, kind: command.kind! })
  }
  return [...byName.values()].filter((item): item is SessionCommand => item !== null)
}

export function sessionModes(controls: ExternalControls | undefined, kind: ModeKind) {
  const state = kind === 'permission' ? controls?.modes : controls?.plan_mode
  const allowed = kind === 'permission' ? controls?.capabilities?.permission_modes : controls?.capabilities?.plan_mode
  const items = state?.available_modes
  if (allowed === false || !state?.supported || (state.kind && state.kind !== kind) || !Array.isArray(items)) return []
  const seen = new Set<string>()
  return items.flatMap((item) => {
    const id = item?.id?.trim()
    if (!id || id !== item.id || seen.has(id)) return []
    seen.add(id)
    return [{ ...item, id }]
  })
}

interface SessionModeChange extends SessionCommandTarget {
  readonly signal: AbortSignal
  readonly kind: ModeKind
  readonly choice?: { readonly id: string; readonly warning: boolean; readonly permission: string; readonly plan: string }
}

export function useChangeSessionModeMutation({ teamId, botId, sessionId, scope }: SessionControlTarget) {
  const mutationKey = ['session-mode-change', teamId, botId, sessionId, scope] as const
  const pending = useIsMutating({ mutationKey, exact: true }) > 0
  const mutation = useMutation({
    mutationKey,
    networkMode: 'always',
    gcTime: 0,
    retry: false,
    mutationFn: async (change: SessionModeChange) => {
      const queryKey = sessionControlKey(change)
      if (!change.choice) {
        await appQueryClient.invalidateQueries({ queryKey, exact: true })
        return
      }
      const { data } = await patchBotsByBotIdSessionsBySessionIdRuntimeControlsMode({
        ...runtimeRequestOptions(change, change.signal),
        body: { mode_kind: change.kind, mode_id: change.choice.id },
      })
      appQueryClient.setQueryData<ExternalControls>(queryKey, (prev) =>
        prev ? { ...prev, [change.kind === 'permission' ? 'modes' : 'plan_mode']: data } : prev,
      )
      void appQueryClient.invalidateQueries({ queryKey: sessionKeys.detail(change.teamId, change.botId, change.sessionId) })
    },
  })
  return { pending, mutation }
}

export async function verifySessionCommand(
  target: SessionCommandTarget,
  command: SessionCommand,
  signal = AbortSignal.timeout(15_000),
) {
  const controls = appQueryClient.getQueryData<ExternalControls>(sessionControlKey(target))
    ?? await readSessionControls(target, signal)
  if (!sessionCommands(controls.commands).some((item) => item.name === command.name && item.kind === command.kind)) {
    throw new UserFacingError(getMessages().errors_runtime_control_command_unavailable())
  }
  return controls
}

export const useRunSessionCommandMutation = createScopedMutation<
  SessionCommandResult | null,
  SessionCommandTarget & { readonly command: SessionCommand; readonly connected: (beforeSend: boolean) => boolean }
>({
  networkMode: 'always',
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async (target) => {
    if (target.command.kind === 'turn') throw new UserFacingError(getMessages().errors_runtime_control_command_unavailable())
    if (!target.connected(true)) return null
    const { data } = await postBotsByBotIdSessionsBySessionIdRuntimeControlsCommands({
      ...runtimeRequestOptions(target, undefined, 120_000),
      body: { command: target.command.name },
    })
    return target.connected(false) ? (data ?? {}) : null
  },
  invalidateKeys: (teamId, data, { command, botId, sessionId }) =>
    data && command.kind === 'operation' ? [sessionKeys.status(teamId, botId, sessionId)] : [],
})

export function useSessionGoalQuery(target: SessionControlTarget, changing: boolean) {
  return useQuery({
    queryKey: goalKey(target),
    queryFn: async ({ signal }): Promise<SessionGoal | null> => {
      const { data } = await getBotsByBotIdSessionsBySessionIdRuntimeControlsGoal(runtimeRequestOptions(target, signal))
      const goal = data?.goal
      return goal?.objective?.trim() && goalStates.some((state) => state === goal.status) ? (goal as SessionGoal) : null
    },
    enabled: !changing,
    gcTime: 0,
    retry: false,
    staleTime: 0,
    refetchOnWindowFocus: true,
    refetchInterval: (query) => (query.state.error ? false : 3_000),
  })
}

export function isGoalCommand(command: SessionCommand): boolean {
  return command.name === 'goal' && command.kind === 'turn' && !command.skill
}

export async function verifyGoalResume(
  target: SessionControlTarget,
  previous: SessionGoal,
  _modeId: string,
  _signal?: AbortSignal,
) {
  if (currentWorkspaceSessionKey() !== target.scope || getCurrentTeamId() !== target.teamId
    || previous.status === 'active' || previous.status === 'complete') {
    throw new UserFacingError(getMessages().chat_goal_changed())
  }
  const controls = appQueryClient.getQueryData<ExternalControls>(sessionControlKey(target))
  if (controls?.plan_mode?.current_mode_id?.trim().toLowerCase() === 'plan') {
    throw new UserFacingError(getMessages().errors_runtime_control_goal_requires_default_mode())
  }
}

export async function verifyTypedGoalResume(target: SessionCommandTarget, mode: string, signal: AbortSignal) {
  const previous = appQueryClient.getQueryState<SessionGoal | null>(goalKey(target))
  if (!previous?.data) throw new UserFacingError(getMessages().chat_goal_changed())
  await verifyGoalResume(target, previous.data, mode, signal)
}

export const useChangeSessionGoalMutation = createScopedMutation<
  void,
  SessionControlTarget & { readonly action: 'pause' | 'clear'; readonly previous: SessionGoal; readonly connected: () => boolean }
>({
  networkMode: 'always',
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async (change) => {
    if (!change.connected()) return
    await postBotsByBotIdSessionsBySessionIdRuntimeControlsGoal({
      ...runtimeRequestOptions(change),
      body: { action: change.action },
    })
  },
  invalidateKeys: (_teamId, _data, change) => [goalKey(change)],
})
