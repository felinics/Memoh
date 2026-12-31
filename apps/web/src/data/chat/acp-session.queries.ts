import { useIsMutating, useMutation, useQuery } from '@tanstack/react-query'
import {
  deleteBotsByBotIdSessionsBySessionIdAcpRuntimeNativeSession,
  getBotsByBotIdSessionsBySessionIdAcpRuntime,
  patchBotsByBotIdSessionsBySessionIdAcpRuntimeModel,
  patchBotsByBotIdSessionsBySessionIdAcpRuntimeReasoning,
  patchBotsByBotIdSessionsBySessionIdRuntimeControlsMode,
  postBotsByBotIdSessionsBySessionIdAcpRuntime,
  type AcpagentRuntimeStatus,
  type SessionSession,
} from '@memohai/sdk'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { appQueryClient } from '../sync/query-client'
import { getCurrentTeamId, hasWorkspaceScope } from '../transport/client'
import { runtimeRequestOptions, type SessionControlTarget } from './runtime-controls.queries'
import { sessionKeys } from './sessions.queries'

interface Option { id: string; name: string; description?: string }

function choices(supported: boolean | undefined, items: unknown): Option[] {
  if (supported !== true || !Array.isArray(items)) return []
  const seen = new Set<string>()
  return items.flatMap((item) => {
    const id = typeof item?.id === 'string' ? item.id.trim() : ''
    if (!id || id !== item.id || seen.has(id)) return []
    seen.add(id)
    return [{
      id,
      name: typeof item.name === 'string' && item.name.trim() ? item.name.trim() : id,
      description: typeof item.description === 'string' ? item.description.trim() || undefined : undefined,
    }]
  })
}

export function acpOptions(raw: AcpagentRuntimeStatus | undefined) {
  if (!raw) return undefined
  return {
    models: choices(raw.models?.supported, raw.models?.available_models),
    modes: choices(raw.modes?.supported, raw.modes?.available_modes),
    efforts: choices(raw.reasoning?.supported, raw.reasoning?.available_efforts),
    modelId: raw.models?.current_model_id || raw.default_model_id || '',
    mode: raw.modes?.current_mode_id ?? '',
    effort: raw.reasoning?.current_effort ?? '',
    commands: Array.isArray(raw.available_commands)
      ? raw.available_commands.flatMap((cmd) => (typeof cmd?.name === 'string' && /^[^/\s]\S*$/.test(cmd.name) ? [cmd.name] : []))
      : [],
  }
}

type Target = SessionControlTarget
export const ACP_RESUME_FAILED = 'external_runtime.session_resume_failed'
export type AcpSetting = { mode: string } | { model: string; effort?: string }

const runtimeKey = (target: Target) => ['acp-session', target.teamId, target.botId, target.sessionId, target.scope] as const
const active = (target: Target, signal?: AbortSignal) =>
  !signal?.aborted && Boolean(target.scope) && currentWorkspaceSessionKey() === target.scope
  && getCurrentTeamId() === target.teamId && hasWorkspaceScope(target.teamId)

function toSnapshot(raw: AcpagentRuntimeStatus, target: Target, opening?: SessionSession) {
  const live = acpOptions(raw)
  if (!live) throw new Error('ACP_SESSION_UNCONFIRMED')
  const session = opening ?? appQueryClient.getQueryData<SessionSession>(
    sessionKeys.detail(target.teamId, target.botId, target.sessionId),
  )
  const saved = session?.runtime_metadata?.permission_mode ?? session?.metadata?.permission_mode ?? ''
  const savedMode = typeof saved === 'string' ? saved : ''
  return {
    ...live,
    busy: raw.state === 'active',
    current: savedMode || live.mode,
    mismatch: savedMode !== '' && !live.modes.some((item) => item.id === savedMode),
  }
}

type Snapshot = ReturnType<typeof toSnapshot>

async function readAcp(target: Target, signal: AbortSignal, start: boolean, opening?: SessionSession) {
  const options = runtimeRequestOptions(target, signal, start ? 45_000 : 15_000)
  const { data } = start
    ? await postBotsByBotIdSessionsBySessionIdAcpRuntime(options)
    : await getBotsByBotIdSessionsBySessionIdAcpRuntime(options)
  return toSnapshot(data, target, opening)
}

export async function startAcpSession(
  target: Target,
  signal: AbortSignal,
  opening: SessionSession,
  _expected?: { permissionMode?: string; acpModelId?: string; acpReasoningEffort?: string },
) {
  appQueryClient.setQueryData(runtimeKey(target), await readAcp(target, signal, true, opening))
}

async function updateAcp({ target, initial, setting, signal }: { target: Target; initial: Snapshot; setting: AcpSetting; signal: AbortSignal }) {
  const request = runtimeRequestOptions(target, signal)
  const queryKey = runtimeKey(target)
  const detailKey = sessionKeys.detail(target.teamId, target.botId, target.sessionId)
  if ('mode' in setting) {
    await patchBotsByBotIdSessionsBySessionIdRuntimeControlsMode({ ...request, body: { mode_kind: 'permission', mode_id: setting.mode } })
    appQueryClient.setQueryData<Snapshot>(queryKey, (prev) =>
      prev ? { ...prev, mode: setting.mode, current: setting.mode, mismatch: false } : prev,
    )
    void appQueryClient.invalidateQueries({ queryKey: detailKey })
    return
  }
  let latest = initial
  if (latest.modelId !== setting.model || latest.mismatch) {
    const { data } = await patchBotsByBotIdSessionsBySessionIdAcpRuntimeModel({ ...request, body: { model_id: setting.model } })
    latest = toSnapshot(data, target)
    appQueryClient.setQueryData(queryKey, latest)
  }
  if (setting.effort && latest.effort !== setting.effort) {
    const { data } = await patchBotsByBotIdSessionsBySessionIdAcpRuntimeReasoning({ ...request, body: { reasoning_effort: setting.effort } })
    appQueryClient.setQueryData(queryKey, toSnapshot(data, target))
  }
  void appQueryClient.invalidateQueries({ queryKey: detailKey })
}

export function useAcpSession(target: Target, enabled: boolean) {
  const queryKey = runtimeKey(target)
  const query = useQuery({
    queryKey,
    queryFn: ({ signal }) => readAcp(target, signal, !appQueryClient.getQueryData(queryKey)),
    enabled: enabled && active(target),
    retry: false,
    retryOnMount: false,
    refetchOnWindowFocus: true,
    staleTime: 0,
    gcTime: 0,
  })
  const mutationKey = [...queryKey, 'settings']
  const pending = useIsMutating({ mutationKey, exact: true }) > 0
  const mutation = useMutation({ mutationKey, networkMode: 'always', retry: false, gcTime: 0, mutationFn: updateAcp })
  const reset = useMutation({
    mutationKey,
    networkMode: 'always',
    retry: false,
    gcTime: 0,
    mutationFn: async ({ turnId, signal }: { turnId: string; signal: AbortSignal }) => {
      await deleteBotsByBotIdSessionsBySessionIdAcpRuntimeNativeSession(runtimeRequestOptions(target, signal))
      void appQueryClient.invalidateQueries({ queryKey: sessionKeys.detail(target.teamId, target.botId, target.sessionId) })
      void appQueryClient.resetQueries({ queryKey, exact: true })
      return turnId
    },
  })
  const data = enabled && query.isSuccess ? query.data : undefined

  return {
    data,
    pending,
    loading: enabled && query.isFetching,
    unavailable: enabled && !query.isFetching && !data,
    lastResetTurn: reset.data,
    reset: (turnId: string, signal: AbortSignal) => reset.mutateAsync({ turnId, signal }),
    retry: () => {
      if (enabled && !query.isFetching) {
        void appQueryClient.fetchQuery({
          queryKey, networkMode: 'always', staleTime: 0, retry: false, queryFn: ({ signal }) => readAcp(target, signal, true),
        }).catch(() => undefined)
      }
    },
    verifyTurn: async (signal: AbortSignal) =>
      Boolean(data && !data.mismatch && !pending && !query.isFetching && active(target, signal)),
    change: async (setting: AcpSetting, signal: AbortSignal) => {
      if (!data || pending || query.isFetching) throw new Error('ACP_SESSION_UNCONFIRMED')
      await mutation.mutateAsync({ target, initial: data, setting, signal })
    },
  }
}
