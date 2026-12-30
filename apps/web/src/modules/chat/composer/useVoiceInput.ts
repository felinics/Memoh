import { useEffect, useLayoutEffect, useMemo, useRef, type RefObject } from 'react'
import { createStore, useStore } from 'zustand'
import { toast } from 'sonner'
import { transcribeAudio, useBotQuery, useBotSettingsQuery } from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { canManageBotPermissions } from '@/modules/bots/shared/permissions'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useTargetOrchestrator } from '@/shared/targets'

export type VoiceInputState = 'idle' | 'acquiring' | 'recording' | 'interrupted' | 'limited' | 'transcribing' | 'failed'

const VOICE_BAR_STEP_PX = 5 // 2px bar + 3px gap
const VOICE_BAR_MIN_COUNT = 24
export const VOICE_BAR_ACTIVE_LEVEL = 0.08
export const VOICE_BAR_MAX_PX = 24

function preferredVoiceMimeType(): string {
  if (typeof MediaRecorder === 'undefined') return ''
  const candidates = [
    'audio/webm;codecs=opus',
    'audio/webm',
    'audio/mp4',
    'audio/ogg;codecs=opus',
  ]
  return candidates.find((type) => MediaRecorder.isTypeSupported(type)) ?? ''
}

function voiceFileExtension(mimeType: string): string {
  if (mimeType.includes('mp4')) return 'm4a'
  if (mimeType.includes('ogg')) return 'ogg'
  return 'webm'
}

function resizeBars(prev: readonly number[], nextCount: number): number[] {
  if (prev.length === nextCount) return [...prev]
  return prev.length > nextCount
    ? prev.slice(prev.length - nextCount)
    : [...Array<number>(nextCount - prev.length).fill(0), ...prev]
}

// Leave room for the final chunk and the data URL prefix under the 10 MB
// base64 limit of the DashScope transcription adapter.
const WARN_BYTES = 6_000_000
const STOP_BYTES = 7_000_000
const MAX_BYTES = 7_499_900

interface RecordingSnapshot {
  state: VoiceInputState
  bars: number[]
  seconds: number
  nearLimit: boolean
}

function createVoiceSession() {
  const store = createStore<RecordingSnapshot>(() => ({
    state: 'idle',
    bars: Array<number>(VOICE_BAR_MIN_COUNT).fill(0),
    seconds: 0,
    nearLimit: false,
  }))
  let pending: { file: File; modelId: string; teamId?: string } | undefined
  let request: AbortController | undefined
  let recorder: MediaRecorder | undefined
  let stream: MediaStream | undefined
  let audioCtx: AudioContext | undefined
  let frame = 0
  let timer: ReturnType<typeof setInterval> | undefined
  let version = 0
  let confirmed = false
  let onTranscript: ((text: string) => void) | undefined

  function release() {
    cancelAnimationFrame(frame)
    clearInterval(timer)
    void audioCtx?.close().catch(() => {})
    audioCtx = undefined
    stream?.getTracks().forEach((track) => track.stop())
    stream = undefined
    recorder = undefined
  }

  function cancel() {
    version++
    request?.abort()
    request = undefined
    pending = undefined
    if (recorder?.state === 'recording') recorder.stop()
    release()
    store.setState(store.getInitialState())
  }

  async function transcribe() {
    if (!pending || request || !onTranscript) return
    const controller = new AbortController()
    request = controller
    store.setState({ state: 'transcribing' })
    const timeout = setTimeout(() => controller.abort(), 120_000)
    try {
      const text = await transcribeAudio({ ...pending, signal: controller.signal })
      if (request !== controller || !onTranscript) return
      pending = undefined
      store.setState(store.getInitialState())
      if (text) onTranscript(text)
      else toast.error(getMessages().chat_voiceInput_empty())
    } catch (error) {
      if (request !== controller) return
      store.setState({ state: 'failed' })
      if (!controller.signal.aborted) toastApiError(error, getMessages().chat_voiceInput_failed())
    } finally {
      clearTimeout(timeout)
      if (request === controller) request = undefined
    }
  }

  function startMeters(input: MediaStream) {
    const started = performance.now()
    timer = setInterval(() => {
      store.setState({ seconds: Math.floor((performance.now() - started) / 1000) })
    }, 1000)
    if (typeof AudioContext === 'undefined') return
    const ctx = new AudioContext()
    audioCtx = ctx
    void ctx.resume().catch(() => {})
    const analyser = ctx.createAnalyser()
    analyser.fftSize = 1024
    analyser.smoothingTimeConstant = 0.5
    ctx.createMediaStreamSource(input).connect(analyser)
    const data = new Float32Array(analyser.fftSize)
    let lastSample = 0
    const tick = (now: number) => {
      if (audioCtx !== ctx) return
      if (now - lastSample >= 80) {
        lastSample = now
        analyser.getFloatTimeDomainData(data)
        let sum = 0
        for (const sample of data) sum += sample * sample
        const level = Math.min(1, Math.sqrt(sum / data.length) * 8)
        store.setState(({ bars }) => ({ bars: [...bars.slice(1), level] }))
      }
      frame = requestAnimationFrame(tick)
    }
    frame = requestAnimationFrame(tick)
  }

  async function start(modelId: string, teamId?: string) {
    if (store.getState().state !== 'idle') return
    const source = ++version
    store.setState({ state: 'acquiring' })
    try {
      const input = await navigator.mediaDevices.getUserMedia({
        audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true },
      })
      if (version !== source || !onTranscript) {
        input.getTracks().forEach((track) => track.stop())
        return
      }
      stream = input
      const mimeType = preferredVoiceMimeType()
      const capture = new MediaRecorder(input, mimeType ? { mimeType } : undefined)
      recorder = capture
      confirmed = false
      const chunks: Blob[] = []
      let bytes = 0
      let limited = false
      function interrupt() {
        if (recorder !== capture) return
        confirmed = false
        if (capture.state === 'recording') capture.stop()
      }

      input.getAudioTracks().forEach((track) => track.addEventListener('ended', interrupt, { once: true }))
      capture.onerror = interrupt
      capture.ondataavailable = ({ data }) => {
        if (recorder !== capture || !data.size) return
        chunks.push(data)
        bytes += data.size
        if (bytes >= STOP_BYTES && capture.state === 'recording') {
          limited = true
          interrupt()
        } else if (bytes >= WARN_BYTES) {
          store.setState({ nearLimit: true })
        }
      }
      capture.onstop = () => {
        if (recorder !== capture) return
        release()
        if (!bytes || bytes > MAX_BYTES) {
          store.setState(store.getInitialState())
          const m = getMessages()
          toast.error(bytes ? m.chat_voiceInput_tooLarge() : m.chat_voiceInput_empty())
          return
        }
        const type = chunks[0]?.type || capture.mimeType || mimeType || 'audio/webm'
        const file = new File(chunks, `voice-input.${voiceFileExtension(type)}`, { type })
        pending = { file, modelId, teamId }
        // Browsers also fire stop on device loss. Only the confirm button
        // authorizes the upload, even if a complete clip is available.
        if (confirmed) void transcribe()
        else store.setState({ state: limited ? 'limited' : 'interrupted' })
      }

      capture.start(1000)
      startMeters(input)
      store.setState({ state: 'recording' })
    } catch (error) {
      if (version !== source) return
      cancel()
      const m = getMessages()
      if (error instanceof DOMException && (error.name === 'NotAllowedError' || error.name === 'SecurityError')) {
        toast.error(m.chat_voiceInput_permissionDenied())
      } else {
        toastApiError(error, m.chat_voiceInput_failed())
      }
    }
  }

  function stop() {
    if (recorder?.state === 'recording') {
      confirmed = true
      recorder.stop()
    } else if (pending) {
      void transcribe()
    }
  }

  function attach(listener: (text: string) => void) {
    onTranscript = listener
    return () => {
      if (onTranscript === listener) onTranscript = undefined
    }
  }

  return { store, start, stop, cancel, attach, isAttached: () => Boolean(onTranscript) }
}

// A layout switch replaces the composer within the same React commit.
// Keep only mounted sessions and release the mic when the last owner leaves.
const sessions = new Map<string, ReturnType<typeof createVoiceSession>>()

export interface UseVoiceInputOptions {
  readonly botId: string
  readonly draftKey: string
  readonly teamId?: string
  readonly disabled?: boolean
  readonly settingsPending?: boolean
  readonly stripRef: RefObject<HTMLDivElement | null>
  readonly onTranscript: (text: string) => void
  readonly onNotConfigured?: () => void
}

export interface VoiceInputController {
  readonly state: VoiceInputState
  readonly bars: readonly number[]
  readonly nearLimit: boolean
  readonly formattedSeconds: string
  readonly hasModelConfigured: boolean
  readonly isSettingsPending: boolean
  readonly start: () => Promise<void>
  readonly stop: () => void
  readonly cancel: () => void
}

export function useVoiceInput({
  botId,
  draftKey,
  teamId,
  disabled = false,
  settingsPending = false,
  stripRef,
  onTranscript,
  onNotConfigured,
}: UseVoiceInputOptions): VoiceInputController {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const scope = draftKey
  const session = useMemo(() => sessions.get(scope) ?? createVoiceSession(), [scope])
  const { state, bars, seconds, nearLimit } = useStore(session.store)
  const transcriptRef = useRef(onTranscript)

  useLayoutEffect(() => {
    transcriptRef.current = onTranscript
  }, [onTranscript])

  useLayoutEffect(() => {
    sessions.set(scope, session)
    const detach = session.attach((text) => transcriptRef.current(text))
    return () => {
      detach()
      queueMicrotask(() => {
        if (session.isAttached()) return
        session.cancel()
        if (sessions.get(scope) === session) sessions.delete(scope)
      })
    }
  }, [scope, session])

  const botQuery = useBotQuery(botId, {
    enabled: Boolean(botId),
    teamId,
  })
  const botSettingsQuery = useBotSettingsQuery(botId, undefined, {
    enabled: Boolean(botId),
    teamId,
  })
  const botHandle = botQuery.data?.name?.trim() || botId
  const canConfigureVoice = botQuery.data
    ? canManageBotPermissions(botQuery.data.current_user_permissions)
    : Boolean(onNotConfigured)
  const transcriptionModelId = botSettingsQuery.data?.transcription_model_id?.trim() ?? ''
  const isSettingsPending = settingsPending || botSettingsQuery.isPending

  useEffect(() => {
    const el = stripRef.current
    if (state === 'idle' || !el || typeof ResizeObserver === 'undefined') return

    const applyWidth = (width: number) => {
      if (width <= 0) return
      const nextCount = Math.max(VOICE_BAR_MIN_COUNT, Math.floor((width + 3) / VOICE_BAR_STEP_PX))
      const prev = session.store.getState().bars
      if (prev.length !== nextCount) session.store.setState({ bars: resizeBars(prev, nextCount) })
    }

    const observer = new ResizeObserver((entries) => {
      const width = entries[0]?.contentRect.width ?? el.getBoundingClientRect().width
      applyWidth(width)
    })
    observer.observe(el)
    return () => {
      observer.disconnect()
    }
  }, [session, state, stripRef])

  async function start() {
    if (disabled || !botId || state !== 'idle' || isSettingsPending) return

    if (!transcriptionModelId) {
      function openTranscriptionTarget() {
        if (targetOrchestrator) {
          targetOrchestrator.invokeTarget({
            target: 'bot.model.transcription',
            params: botHandle ? { handle: botHandle } : undefined,
          })
          return
        }
        onNotConfigured?.()
      }

      const canOpenTarget = canConfigureVoice && (Boolean(targetOrchestrator) || Boolean(onNotConfigured))
      toast.info(
        m.chat_voiceInput_notConfigured(),
        canOpenTarget
          ? {
              action: {
                label: m.bots_overview_reminderAction(),
                onClick: openTranscriptionTarget,
              },
            }
          : undefined,
      )
      if (canOpenTarget) {
        openTranscriptionTarget()
      }
      return
    }

    if (!navigator.mediaDevices?.getUserMedia || typeof MediaRecorder === 'undefined') {
      toast.error(m.chat_voiceInput_unsupported())
      return
    }

    await session.start(transcriptionModelId, teamId)
  }

  const minutes = Math.floor(seconds / 60)
  const restSeconds = seconds % 60
  const formattedSeconds = `${minutes}:${String(restSeconds).padStart(2, '0')}`

  return {
    state,
    bars,
    formattedSeconds,
    nearLimit,
    hasModelConfigured: Boolean(transcriptionModelId),
    isSettingsPending,
    start,
    stop: session.stop,
    cancel: session.cancel,
  }
}
