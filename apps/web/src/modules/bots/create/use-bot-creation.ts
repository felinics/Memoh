import { useQueryClient } from '@tanstack/react-query'
import { validateBotAvatarConfig, type BotAvatarConfig } from '@memohai/ui'
import { useEffect, useEffectEvent, useRef, useState } from 'react'
import {
  apiErrorStatus,
  asBotCreateEvent,
  botKeys,
  currentWorkspaceSessionKey,
  fetchBot,
  fetchBotGrants,
  useGrantBotUserAccessMutation,
  type InitialGrant,
  notifyWorkspaceResourcesChanged,
  openBotCreateStream,
  openContainerCreateStream,
  readBotCreation,
  reduceBotCreateProgressEvent,
  saveBotCreation,
  useUpsertBotSettingsMutation,
  workspaceExtensions,
  type BotCreationFlow,
  type BotCreateProgressState,
  type BotCreateSseEvent,
  type BotDetailResult,
  type PendingBotCreation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { withBotAvatarMetadata } from '@/shared/bot-avatar'
import { toastApiError } from '@/shared/feedback/toast-error'
import { hasBotPermission } from '../shared/permissions'

interface Options {
  flow: BotCreationFlow
  scope: string
  teamId: string
  active?: boolean
  existingBotId?: string
  onSuccess: (bot: BotDetailResult, savedModelId?: string) => void
  onError?: (error: unknown) => void
}

interface Form {
  displayName: string
  avatar: BotAvatarConfig
  avatarUrl?: string
  modelId: string
  aclPreset?: string
  grants?: InitialGrant[]
}

type Recovery = 'resume' | 'workspace' | 'settings' | 'unavailable'

function requestKey() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, '0')).join('')
}

export function useBotCreation({
  flow, scope, teamId, active = true, existingBotId, onSuccess, onError,
}: Options) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const settings = useUpsertBotSettingsMutation()
  const grantAccess = useGrantBotUserAccessMutation()
  const current = useRef<AbortController | null>(null)
  const [stored, setPending] = useState(() => readBotCreation(scope, flow))
  const [dismissed, setDismissed] = useState(false)
  const pending: PendingBotCreation | null = stored
    ?? (existingBotId && !dismissed ? { botId: existingBotId } : null)
  const [recovery, setRecovery] = useState<Recovery>('resume')
  const [busy, setBusy] = useState(false)
  const [applying, setApplying] = useState(false)
  const [progress, setProgress] = useState<BotCreateProgressState>({})

  function release(controller: AbortController) {
    if (current.current !== controller) return
    current.current = null
    setBusy(false)
    setApplying(false)
  }

  function cancel() {
    const controller = current.current
    if (!controller) return
    controller.abort()
    release(controller)
  }

  const cancelOnLeave = useEffectEvent(cancel)
  useEffect(() => () => cancelOnLeave(), [active, scope, teamId])

  function remember(value: PendingBotCreation | null) {
    saveBotCreation(scope, flow, value)
    setPending(value)
  }

  function discard() {
    if (current.current) return
    remember(null)
    setDismissed(true)
    setRecovery('resume')
  }

  async function run(form?: Form, skipModel = false) {
    if (!active || current.current || !scope || currentWorkspaceSessionKey() !== scope) return
    const attempt = pending ?? (form && { ...form, requestKey: requestKey() })
    if (!attempt) return
    const controller = new AbortController()
    current.current = controller
    const { signal } = controller
    const live = () => !signal.aborted && currentWorkspaceSessionKey() === scope
    setBusy(true)
    setProgress({})
    setRecovery('resume')

    let botId = 'botId' in attempt ? attempt.botId : ''
    let progressState: BotCreateProgressState = {}
    let submitted = false
    let streamRejected = false
    let savingModel = false
    const modelId = attempt.modelId
    const canResume = (bot: BotDetailResult) =>
      bot.id === botId && bot.status !== 'deleting' && hasBotPermission(bot.current_user_permissions, 'manage')

    async function follow(stream: AsyncIterable<BotCreateSseEvent>) {
      for await (const raw of stream) {
        if (!live()) return
        if (raw.type === 'error' || raw.type === 'failed') {
          streamRejected = true
          throw raw
        }
        const event = asBotCreateEvent(raw)
        if (!event) continue
        if (event.type === 'ready' || event.type === 'bot_created') {
          if (!event.bot.id) throw new Error(m.common_requestFailed())
          if (!botId) {
            botId = event.bot.id
            remember({ botId, modelId, grants: attempt?.grants })
          }
          if (event.type === 'ready' && event.bot.status === 'ready') return event.bot
        }
        progressState = reduceBotCreateProgressEvent(progressState, event)
        setProgress(progressState)
      }
    }

    try {
      let bot: BotDetailResult | undefined
      if (!stored && 'botId' in attempt) remember(attempt)

      if ('requestKey' in attempt) {
        const avatar = validateBotAvatarConfig(attempt.avatar)
        if (!avatar) throw new Error(m.common_requestFailed())
        remember(attempt)
        submitted = true
        const metadata: Record<string, unknown> = {
          ...withBotAvatarMetadata(undefined, avatar),
          ...workspaceExtensions().createMetadata?.(attempt),
        }
        const { stream } = await openBotCreateStream({
          display_name: attempt.displayName,
          acl_preset: attempt.aclPreset,
          avatar_url: attempt.avatarUrl,
          metadata,
        }, { signal, teamId, requestKey: attempt.requestKey })
        bot = await follow(stream)
      }

      if (!live()) return
      if (!botId) throw new Error(m.common_requestFailed())

      if (!bot?.current_user_permissions?.length) bot = await fetchBot(botId, signal, teamId)
      if (!live()) return
      if (!canResume(bot)) {
        setRecovery('unavailable')
        return
      }

      if (bot.status === 'failed' && recovery === 'workspace') {
        const { stream } = await openContainerCreateStream(botId, {}, { signal, teamId })
        await follow(stream)
        if (!live()) return
        bot = await fetchBot(botId, signal, teamId)
        if (!live()) return
        if (!canResume(bot)) {
          setRecovery('unavailable')
          return
        }
      }

      if (bot.status !== 'ready') {
        if (bot.status === 'failed') setRecovery('workspace')
        else toastApiError(new Error(m.bots_create_stillProvisioning()))
        return
      }

      if (attempt.grants?.length) {
        // A lost response may have left a grant on the server. Never overwrite later edits on resume.
        const existing = (await fetchBotGrants(botId, teamId, signal)).items ?? []
        if (!live()) return
        for (const [index, body] of attempt.grants.entries()) {
          if (!existing.some(row => row.subject_type === body.subject_type && (body.subject_type === 'everyone' || row.user_id === body.user_id))) {
            await grantAccess.mutateAsync({ botId, body, teamId })
            if (!live()) return
          }
          remember({ botId, modelId, grants: attempt.grants.slice(index + 1) })
        }
      }

      if (modelId && !skipModel) {
        setApplying(true)
        savingModel = true
        await settings.mutateAsync({
          botId,
          scope,
          teamId,
          body: {
            chat_model_id: modelId,
            ...(flow === 'onboarding' && { memory_enabled: true }),
          },
        })
        if (!live()) return
        savingModel = false
        remember({ botId })
      }

      await queryClient.invalidateQueries({ queryKey: botKeys.list(teamId) })
      notifyWorkspaceResourcesChanged(queryClient, teamId)
      if (!live()) return
      remember(null)
      onSuccess(bot, skipModel ? undefined : modelId)
    } catch (error) {
      if (!live()) return
      const status = apiErrorStatus(error)
      if (botId && (status === 403 || status === 404)) setRecovery('unavailable')
      else if (savingModel) setRecovery('settings')
      else if (botId && recovery === 'workspace') setRecovery('workspace')
      else if (
        submitted
        && !botId
        && (streamRejected || [400, 402, 403, 409, 413, 422, 429].includes(status ?? 0))
      ) {
        remember(null)
        if (status === 409 || streamRejected) {
          notifyWorkspaceResourcesChanged(queryClient, teamId)
        }
      }
      if (onError) onError(error)
      else toastApiError(error)
    } finally {
      if (botId && currentWorkspaceSessionKey() === scope && readBotCreation(scope, flow)) {
        void queryClient.invalidateQueries({ queryKey: botKeys.list(teamId) })
        notifyWorkspaceResourcesChanged(queryClient, teamId)
      }
      release(controller)
    }
  }

  return {
    busy,
    applying,
    progress,
    start: (form: Form) => run(form),
    cancel,
    pending,
    recovery,
    discard,
    resume: () => run(),
    skipModel: () => run(undefined, true),
  }
}
